package managed

import (
	"context"
	"errors"
	"time"

	"github.com/alexei-led/claude-proxy/internal/relay"
)

const (
	controlTimeout             = 2 * time.Second
	controlSnapshotMismatch    = "snapshot_mismatch"
	controlRestartUnsupported  = "restart_unsupported"
	controlRestartInvalid      = "restart_invalid"
	controlRestartIncompatible = "restart_incompatible"
	controlRestartBusy         = "restart_busy"
)

// Restart installs a compatible configuration in a live fixed managed broker.
// It never starts another process or gives up the incumbent's listener.
func Restart(ctx context.Context, path string) (Info, error) {
	loc, err := fixedLocation(path)
	if err != nil {
		return Info{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	lock, err := acquire(ctx, loc.lock)
	if err != nil {
		return Info{}, err
	}
	defer func() { _ = lock.Close() }()
	config, err := relay.LoadConfig(loc.config)
	if err != nil {
		return Info{}, err
	}
	if !config.ManagedFixedEndpoint() {
		return Info{}, controlError(controlRestartUnsupported)
	}
	loc, err = locate(loc.config, config)
	if err != nil {
		return Info{}, err
	}
	info, err := exchange(ctx, loc, request{Operation: operationRestart, Generation: loc.identity})
	if errors.Is(err, errNoRegistration) {
		return Info{}, errors.New("no running fixed endpoint registered for this configuration")
	}
	return info, err
}

// restart runs under the broker lock, which protects the serving identity,
// leases, idle timer and all other control operations. Preflight does not
// lock forwarding admission or change the current snapshot.
func (b *broker) restart(generation string, deadline time.Time) string {
	if b.reloadable == nil {
		return controlRestartUnsupported
	}
	config, err := relay.LoadConfig(b.location.config)
	if err != nil || generation != b.location.fixedGeneration(config) {
		return controlRestartInvalid
	}
	if !b.config.CompatibleManagedReload(config) {
		return controlRestartIncompatible
	}
	next := relay.NewServer(config, managedLogger(config, b.log))
	if b.ctx.Err() != nil || !time.Now().Before(deadline) {
		return controlRestartInvalid
	}
	if !b.reloadable.ReplaceIfIdle(b.ctx, next) {
		return controlRestartBusy
	}
	b.server, b.config, b.info.Identity = next, config, generation
	b.idleSince = time.Time{}
	return ""
}

func controlError(code string) error {
	switch code {
	case controlSnapshotMismatch:
		return errSnapshotMismatch
	case controlClientWatchFailed:
		return errClientWatch
	case controlRestartUnsupported:
		return errors.New("restart requires a running managed fixed endpoint")
	case controlRestartInvalid:
		return errors.New("restart preflight failed: configuration invalid or changed, executable differs from the running broker, or control deadline expired")
	case controlRestartIncompatible:
		return errors.New("restart requires unchanged fixed mode, address, profile, local token and router provider; it must retain all serving model IDs and token-count routes without adding client OAuth requirements")
	case controlRestartBusy:
		return errors.New("restart refused while an HTTP request is active")
	default:
		return errors.New("managed proxy rejected the control request")
	}
}
