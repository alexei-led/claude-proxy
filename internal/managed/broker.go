package managed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"runtime/debug"
	"sync"
	"syscall"
	"time"

	"github.com/alexei-led/claude-proxy/internal/relay"
)

const (
	controlLimit = 64
	pollInterval = 250 * time.Millisecond
)

type lease struct {
	watch     *processWatch
	uncertain bool
}

type broker struct {
	mu         sync.Mutex
	leases     map[int]lease
	server     *relay.Server
	info       Info
	closing    bool
	cancel     context.CancelFunc
	idleSince  time.Time
	ctx        context.Context
	config     *relay.Config
	location   location
	reloadable *relay.ReloadableServer
	log        io.Writer
}

// StartDetached uses a short-lived starter so brokers are reaped by the OS,
// not left as unwaited children of Claude after exec.
func StartDetached(ctx context.Context, path, identity string) error {
	config, err := relay.LoadConfig(path)
	if err != nil {
		return err
	}
	loc, err := locate(path, config)
	if err != nil {
		return err
	}
	if loc.identity != identity {
		return errors.New("configuration or installed executable changed during startup")
	}
	file, err := openLog(loc.log)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	// #nosec G204 -- Only the current executable starts a broker; no shell or secrets in arguments.
	command := exec.CommandContext(context.WithoutCancel(ctx), loc.executable, "managed-broker", "--config", loc.config, "--identity", loc.identity)
	command.Env = brokerEnvironment()
	command.Stdout = file
	command.Stderr = file
	command.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := command.Start(); err != nil {
		return errors.New("cannot detach managed proxy")
	}
	return command.Process.Release()
}

// Serve owns one detached broker until cancellation or verified idle shutdown.
func Serve(ctx context.Context, path, identity string) error {
	config, err := relay.LoadConfig(path)
	if err != nil {
		return err
	}
	loc, err := locate(path, config)
	if err != nil {
		return err
	}
	if identity != loc.identity {
		return errors.New("configuration or installed executable changed during startup")
	}
	logFile, err := openLog(loc.log)
	if err != nil {
		return err
	}
	sink := &boundedLog{path: loc.log, file: logFile}
	defer func() { _ = sink.Close() }()
	listener, err := listenManaged(ctx, config, (&net.ListenConfig{}).Listen)
	if err != nil {
		return errors.New("cannot bind managed loopback listener")
	}
	defer func() { _ = listener.Close() }()
	control, err := listenControl(ctx, loc)
	if err != nil {
		return err
	}
	defer func() { _ = control.Close() }()
	return serveBroker(ctx, config, relay.NewServer(config, managedLogger(config, sink)), control, listener, loc, ModeManaged, nil, nil, sink)
}

func listenManaged(ctx context.Context, config *relay.Config, bind func(context.Context, string, string) (net.Listener, error)) (net.Listener, error) {
	if config.ManagedFixedEndpoint() {
		return listenFixed(ctx, config.Listen(), bind)
	}
	return bind(ctx, "tcp4", "127.0.0.1:0")
}

func managedLogger(config *relay.Config, sink io.Writer) *slog.Logger {
	// The detached log is read after the fact, so routine success stays out
	// of it (INFO) unless the configuration asks for more.
	return slog.New(slog.NewJSONHandler(sink, &slog.HandlerOptions{
		Level: config.LogLevel(slog.LevelInfo), ReplaceAttr: relay.NameLevel,
	}))
}

func serveBroker(ctx context.Context, config *relay.Config, server *relay.Server, control, listener net.Listener, loc location, mode string, ready func(), activity func(int, bool, int), sink io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	state := &broker{
		ctx: ctx, cancel: cancel, leases: make(map[int]lease), server: server, location: loc, config: config, log: sink,
		info: Info{Address: listener.Addr().String(), Identity: loc.identity, Version: buildVersion(), PID: os.Getpid(), Mode: mode, FixedEndpoint: config.ManagedFixedEndpoint()},
	}
	serve := server.Serve
	if state.info.FixedEndpoint && mode == ModeManaged {
		state.reloadable = relay.NewReloadableServer(ctx, server)
		defer state.reloadable.Close()
		serve = state.reloadable.Serve
	}
	controlsDone := make(chan error, 1)
	go func() {
		controlsDone <- serveControl(ctx, control, func(connection net.Conn) { state.handle(connection, loc.controlID) })
	}()
	served := make(chan error, 1)
	go func() { served <- serve(ctx, listener) }()
	if ready != nil {
		ready()
	}
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = control.Close()
			controlErr := <-controlsDone
			state.closeWatches()
			return errors.Join(controlErr, <-served)
		case err := <-served:
			cancel()
			_ = control.Close()
			controlErr := <-controlsDone
			state.closeWatches()
			return errors.Join(err, controlErr)
		case controlErr := <-controlsDone:
			canceled := ctx.Err() != nil
			cancel()
			_ = control.Close()
			serverErr := <-served
			state.closeWatches()
			if controlErr == nil && !canceled {
				controlErr = errors.New("managed control listener stopped unexpectedly")
			}
			return errors.Join(controlErr, serverErr)
		case now := <-ticker.C:
			if state.tick(now, config.IdleTimeout()) {
				cancel()
			}
			if activity != nil {
				activity(server.Clients())
			}
		}
	}
}

func (b *broker) handle(connection net.Conn, identity string) {
	defer func() { _ = connection.Close() }()
	deadline := time.Now().Add(controlTimeout)
	_ = connection.SetDeadline(deadline)
	var message request
	if err := json.NewDecoder(io.LimitReader(connection, 8192)).Decode(&message); err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	reply := response{}
	if b.info.FixedEndpoint {
		reply.ControlID = identity
	}
	if message.Identity != identity || b.closing {
		reply.Error = "broker_not_available"
	} else {
		switch message.Operation {
		case operationStatus:
			if b.info.FixedEndpoint && message.Generation != "" && message.Generation != b.info.Identity {
				reply.Error = controlSnapshotMismatch
			}
		case operationRegister:
			if b.info.FixedEndpoint && message.Generation != b.info.Identity {
				reply.Error = controlSnapshotMismatch
				break
			}
			reply.Error = b.register(message.PID, watchProcess)
		case operationStop:
			if len(b.leases) > 0 || !b.server.BeginDrainIfIdle() {
				reply.Error = "broker_busy"
				break
			}
			b.closing = true
			defer b.cancel()
		case operationRestart:
			reply.Error = b.restart(message.Generation, deadline)
		default:
			reply.Error = "unknown_control_operation"
		}
	}
	reply.Info = b.snapshot()
	b.server.SetClients(reply.Sessions, reply.Uncertain)
	if message.Operation == operationStatus && reply.Error == "" {
		stats := b.server.Stats()
		reply.Stats = &stats
	}
	_ = json.NewEncoder(connection).Encode(reply)
}

func (b *broker) register(pid int, watchClient func(int) (*processWatch, error)) string {
	if pid < 1 {
		return "invalid_client"
	}
	watch, err := watchClient(pid)
	if errors.Is(err, os.ErrProcessDone) {
		return "client_exited"
	}
	if err != nil {
		return controlClientWatchFailed
	}
	if old, exists := b.leases[pid]; exists && old.watch != nil {
		old.watch.close()
	}
	// Registration binds a fresh process identity, even if a numeric PID was reused.
	b.leases[pid] = lease{watch: watch}
	b.idleSince = time.Time{}
	return ""
}

func (b *broker) snapshot() Info {
	info := b.info
	info.Sessions = len(b.leases)
	info.Requests = b.server.ActiveRequests()
	for _, lease := range b.leases {
		if lease.watch == nil || lease.uncertain {
			info.Uncertain = true
		}
	}
	return info
}

func (b *broker) tick(now time.Time, idle time.Duration) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for pid, lease := range b.leases {
		if lease.watch == nil {
			continue
		}
		alive, err := lease.watch.alive()
		if err != nil {
			lease.uncertain = true
			b.leases[pid] = lease
			continue
		}
		lease.uncertain = false
		b.leases[pid] = lease
		if !alive {
			lease.watch.close()
			delete(b.leases, pid)
		}
	}
	info := b.snapshot()
	b.server.SetClients(info.Sessions, info.Uncertain)
	if b.reloadable != nil {
		idle = b.config.IdleTimeout()
	}
	if b.info.Mode == ModeManual || idle == 0 || len(b.leases) > 0 || b.server.ActiveRequests() > 0 {
		b.idleSince = time.Time{}
		return false
	}
	if b.idleSince.IsZero() {
		b.idleSince = now
		return false
	}
	if now.Sub(b.idleSince) < idle {
		return false
	}
	beginDrain := b.server.BeginDrainIfIdle
	if b.reloadable != nil {
		beginDrain = func() bool { return b.server.BeginDrainAfterIdle(now, b.idleSince, idle) }
	}
	if !beginDrain() {
		b.idleSince = time.Time{}
		return false
	}
	b.closing = true
	return true
}

func (b *broker) closeWatches() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, lease := range b.leases {
		if lease.watch != nil {
			lease.watch.close()
		}
	}
}

func serveControl(ctx context.Context, listener net.Listener, handle func(net.Conn)) error {
	var handlers sync.WaitGroup
	defer handlers.Wait()
	slots := make(chan struct{}, controlLimit)
	delay := 10 * time.Millisecond
	for {
		connection, err := listener.Accept()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			if recoverableAccept(err) {
				if err := pause(ctx, delay); err != nil {
					return nil
				}
				delay = min(delay*2, time.Second)
				continue
			}
			return errors.New("managed control listener failed")
		}
		delay = 10 * time.Millisecond
		select {
		case slots <- struct{}{}:
		default:
			_ = connection.Close()
			continue
		}
		handlers.Go(func() { defer func() { <-slots }(); handle(connection) })
	}
}

func recoverableAccept(err error) bool {
	for _, code := range []error{syscall.EINTR, syscall.EAGAIN, syscall.ECONNABORTED, syscall.EMFILE, syscall.ENFILE, syscall.ENOBUFS, syscall.ENOMEM} {
		if errors.Is(err, code) {
			return true
		}
	}
	return false
}

func listenControl(ctx context.Context, loc location) (net.Listener, error) {
	control, err := (&net.ListenConfig{}).Listen(ctx, "unix", loc.socket)
	if err != nil {
		return nil, errors.New("cannot bind proxy control socket")
	}
	// Only a startup-lock holder removes stale sockets, not a retiring server.
	control.(*net.UnixListener).SetUnlinkOnClose(false)
	if err := os.Chmod(loc.socket, 0o600); err != nil {
		_ = control.Close()
		return nil, errors.New("cannot secure proxy control socket")
	}
	return control, nil
}

func buildVersion() string {
	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}
	return "development"
}
