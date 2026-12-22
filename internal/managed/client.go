package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"time"

	"github.com/alexei-led/claude-proxy/internal/relay"
)

var (
	errNoRegistration   = errors.New("no matching proxy registration")
	errSnapshotMismatch = errors.New("configuration or executable differs from the serving fixed endpoint; use restart for compatible configuration edits")
	errClientWatch      = errors.New("cannot track the client process; it was not registered")
)

const (
	operationRegister        = "register"
	operationStatus          = "status"
	operationStop            = "stop"
	operationRestart         = "restart"
	controlClientWatchFailed = "client_watch_failed"
	// ModeManaged identifies a launcher-owned server eligible for idle shutdown.
	ModeManaged = "managed"
	// ModeManual identifies an explicitly owned foreground server.
	ModeManual = "manual"
)

// Info reports the serving broker and relay generation without credentials.
type Info struct {
	Mode          string `json:"mode"`
	Address       string `json:"address"`
	Identity      string `json:"identity"`
	Version       string `json:"version"`
	PID           int    `json:"pid"`
	Sessions      int    `json:"sessions"`
	Requests      int    `json:"requests"`
	Uncertain     bool   `json:"tracking_uncertain"`
	FixedEndpoint bool   `json:"fixed_endpoint,omitempty"`
	// Stats is present only in status replies.
	Stats *relay.Stats `json:"stats,omitempty"`
}

// maxControlReply bounds a control reply; stats grow with configured routes.
const maxControlReply = 1 << 20

type request struct {
	Operation  string `json:"operation"`
	Identity   string `json:"identity"`
	PID        int    `json:"pid"`
	Generation string `json:"generation,omitempty"`
}

type response struct {
	Info
	ControlID string `json:"control_id,omitempty"`
	Error     string `json:"error,omitempty"`
}

// Ensure starts or reuses a matching broker and registers this process before exec.
func Ensure(ctx context.Context, path string, config *relay.Config) (Info, error) {
	loc, err := locate(path, config)
	if err != nil {
		return Info{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	unlock, err := lockStartup(ctx, loc)
	if err != nil {
		return Info{}, err
	}
	defer unlock()
	for {
		info, err := exchangeForLaunch(ctx, loc, operationRegister)
		if err == nil || errors.Is(err, errSnapshotMismatch) || errors.Is(err, errClientWatch) {
			return info, err
		}
		// Only a refused or missing socket is stale. A slow or busy broker
		// must keep its socket, so wait for it under the startup deadline.
		if errors.Is(err, errNoRegistration) {
			break
		}
		if err := pause(ctx, 25*time.Millisecond); err != nil {
			return Info{}, err
		}
	}
	if err := removeStaleSocket(loc.socket); err != nil {
		return Info{}, err
	}
	// #nosec G204 -- Start only this installed binary; arguments contain no secrets.
	command := exec.CommandContext(ctx, loc.executable, "managed-start", "--config", loc.config, "--identity", loc.identity)
	command.Env = brokerEnvironment()
	command.Stdout = io.Discard
	command.Stderr = io.Discard
	if err := command.Run(); err != nil {
		return Info{}, errors.New("cannot start managed proxy")
	}
	return waitForBroker(ctx, loc)
}

// Attach registers this process with the running server that matches the
// selected configuration, generation and address. It never starts a server.
// Only a successful call permits sending the local token to that address.
func Attach(ctx context.Context, path string, config *relay.Config) error {
	loc, err := locate(path, config)
	if err != nil {
		return err
	}
	info, err := exchangeForLaunch(ctx, loc, operationRegister)
	if errors.Is(err, errNoRegistration) {
		return errors.New("no registered proxy matches this configuration and installed executable; start it or use run")
	}
	if err != nil {
		return err
	}
	if info.Address != config.Listen() {
		return errors.New("the registered proxy does not serve the configured address; use run")
	}
	return nil
}

func waitForBroker(ctx context.Context, loc location) (Info, error) {
	for {
		info, err := exchange(ctx, loc, request{Operation: operationRegister, PID: os.Getpid(), Generation: loc.identity})
		if err == nil || errors.Is(err, errSnapshotMismatch) || errors.Is(err, errClientWatch) {
			return info, err
		}
		if err := pause(ctx, 25*time.Millisecond); err != nil {
			return Info{}, errors.New("managed proxy did not become ready; inspect its private runtime log")
		}
	}
}

// The stable lock serializes fixed launches and restart, including launches
// that see an edit disabling fixed mode. Keep the default generation lock too.
func lockStartup(ctx context.Context, loc location) (func(), error) {
	lock, err := acquire(ctx, loc.withControl(loc.profileID).lock)
	if err != nil {
		return nil, err
	}
	if loc.controlID == loc.profileID {
		return func() { _ = lock.Close() }, nil
	}
	generationLock, err := acquire(ctx, loc.lock)
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	return func() { _ = generationLock.Close(); _ = lock.Close() }, nil
}

func exchangeForLaunch(ctx context.Context, loc location, operation string) (Info, error) {
	message := request{Operation: operation, PID: os.Getpid(), Generation: loc.identity}
	if loc.controlID != loc.profileID {
		info, err := exchange(ctx, loc.withControl(loc.profileID), message)
		if !errors.Is(err, errNoRegistration) {
			return info, err
		}
	}
	return exchange(ctx, loc, message)
}

func exchange(ctx context.Context, loc location, message request) (Info, error) {
	dialer := net.Dialer{Timeout: time.Second}
	connection, err := dialer.DialContext(ctx, "unix", loc.socket)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return Info{}, errNoRegistration
		}
		return Info{}, errors.New("proxy control connection is unavailable")
	}
	defer func() { _ = connection.Close() }()
	deadline := time.Now().Add(controlTimeout)
	if end, ok := ctx.Deadline(); ok && end.Before(deadline) {
		deadline = end
	}
	_ = connection.SetDeadline(deadline)
	message.Identity = loc.controlID
	if err := json.NewEncoder(connection).Encode(message); err != nil {
		return Info{}, errors.New("managed proxy control request failed")
	}
	var reply response
	if err := json.NewDecoder(io.LimitReader(connection, maxControlReply)).Decode(&reply); err != nil {
		return Info{}, errors.New("invalid managed proxy control response")
	}
	if loc.controlID == loc.profileID {
		if !reply.FixedEndpoint || reply.ControlID != loc.controlID {
			return Info{}, errors.New("invalid fixed endpoint registration")
		}
	} else if reply.Identity != loc.identity {
		return Info{}, errors.New("invalid managed proxy generation")
	}
	if reply.Error != "" {
		return Info{}, controlError(reply.Error)
	}
	if message.Generation != "" && reply.Identity != message.Generation {
		return Info{}, errSnapshotMismatch
	}
	host, port, err := net.SplitHostPort(reply.Address)
	number, parseErr := strconv.Atoi(port)
	if err != nil || parseErr != nil || host != "127.0.0.1" || number < 1 || number > 65535 {
		return Info{}, errors.New("invalid managed proxy address")
	}
	return reply.Info, nil
}

func removeStaleSocket(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || info.Mode()&os.ModeSocket == 0 {
		return errors.New("unsafe stale broker socket")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(stat.Uid) != int64(os.Getuid()) {
		return errors.New("broker socket has a different owner")
	}
	if err := os.Remove(path); err != nil {
		return errors.New("cannot remove stale broker socket")
	}
	return nil
}

func brokerEnvironment() []string {
	result := make([]string, 0, 5)
	for _, name := range []string{"HOME", "PATH", "TMPDIR", "XDG_CACHE_HOME", "XDG_RUNTIME_DIR", "TZ"} {
		if value, ok := os.LookupEnv(name); ok {
			result = append(result, name+"="+value)
		}
	}
	return result
}

// Status returns the serving fixed endpoint or current default generation.
func Status(ctx context.Context, path string) (Info, error) {
	info, config, err := inspect(ctx, path, operationStatus)
	if !errors.Is(err, errNoRegistration) {
		return info, err
	}
	// A successful TCP connection is only a listening-port observation. Never
	// send credentials or claim that an unregistered listener is this proxy.
	connection, probeErr := (&net.Dialer{Timeout: 200 * time.Millisecond}).DialContext(ctx, "tcp4", config.Listen())
	if connection != nil {
		_ = connection.Close()
	}
	if ctx.Err() != nil {
		return Info{}, errors.New("proxy status check canceled or timed out")
	}
	if probeErr == nil {
		return Info{}, fmt.Errorf("no matching registration for selected config and installed %s; configured address is listening at %s (may be an older or manually started proxy; configuration/version not verified)", buildVersion(), config.Listen())
	}
	return Info{}, fmt.Errorf("no matching registration for selected config and installed %s; configured address %s could not be reached; other generations may use different ports", buildVersion(), config.Listen())
}

// Stop closes an idle broker; active clients are never interrupted.
func Stop(ctx context.Context, path string) (Info, error) {
	info, _, err := inspect(ctx, path, operationStop)
	return info, err
}

func inspect(ctx context.Context, path, operation string) (Info, *relay.Config, error) {
	loc, err := fixedLocation(path)
	if err != nil {
		return Info{}, nil, err
	}
	message := request{Operation: operation}
	info, err := exchange(ctx, loc, message)
	if !errors.Is(err, errNoRegistration) {
		return info, nil, err
	}
	config, err := relay.LoadConfig(loc.config)
	if err != nil {
		return Info{}, nil, err
	}
	if config.ManagedFixedEndpoint() {
		return Info{}, config, errNoRegistration
	}
	loc, err = locate(loc.config, config)
	if err != nil {
		return Info{}, nil, err
	}
	info, err = exchange(ctx, loc, message)
	return info, config, err
}
