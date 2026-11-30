package managed

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/alexei-led/claude-proxy/internal/relay"
)

// ServeForeground registers a manually owned server in the shared discovery
// registry. Existing matching servers are reported, never replaced or promoted.
func ServeForeground(ctx context.Context, path string, config *relay.Config, logger *slog.Logger, activity func(int, bool, int)) error {
	loc, err := locate(path, config)
	if err != nil {
		return err
	}
	startup, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	release, err := lockStartup(startup, loc)
	if err != nil {
		return err
	}
	unlock := sync.OnceFunc(release)
	defer unlock()
	for {
		info, err := exchangeForLaunch(startup, loc, operationStatus)
		if err == nil {
			logger.Info("already running", "profile", config.Profile(), "listen", info.Address, "pid", info.PID, "mode", info.Mode, "version", info.Version)
			return nil
		}
		if errors.Is(err, errSnapshotMismatch) {
			return err
		}
		// Only a refused or missing socket is stale; see Ensure.
		if errors.Is(err, errNoRegistration) {
			break
		}
		if err := pause(startup, 25*time.Millisecond); err != nil {
			return err
		}
	}
	if err := removeStaleSocket(loc.socket); err != nil {
		return err
	}
	listener, err := listenFixed(startup, config.Listen(), (&net.ListenConfig{}).Listen)
	if err != nil {
		return errors.New("cannot bind configured loopback listener; inspect the port or restart an older unregistered proxy")
	}
	defer func() { _ = listener.Close() }()
	control, err := listenControl(ctx, loc)
	if err != nil {
		return err
	}
	defer func() { _ = control.Close() }()
	logger.Info("starting", "profile", config.Profile(), "listen", listener.Addr().String(), "pid", os.Getpid(), "mode", ModeManual, "version", buildVersion())
	defer logger.Info("stopped", "profile", config.Profile(), "mode", ModeManual)
	return serveBroker(ctx, config, relay.NewServer(config, logger), control, listener, loc, ModeManual, unlock, activity, nil)
}

// A retiring registered server can close control just before releasing TCP.
// These are bounded local startup retries, never provider request retries.
func listenFixed(ctx context.Context, address string, bind func(context.Context, string, string) (net.Listener, error)) (net.Listener, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	for {
		listener, err := bind(ctx, "tcp4", address)
		if err == nil {
			return listener, nil
		}
		if !errors.Is(err, syscall.EADDRINUSE) {
			return nil, err
		}
		if err := pause(ctx, 25*time.Millisecond); err != nil {
			return nil, err
		}
	}
}
