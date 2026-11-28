package chatgpt

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

const (
	codexLockWait = 10 * time.Second
	codexLockPoll = 20 * time.Millisecond
	piLockStale   = 30 * time.Second
	piLockRenew   = 10 * time.Second
)

func lockCredential(ctx context.Context, path string, format codexFormat) (func(), error) {
	if format == piAuthFormat {
		return lockPiCredential(ctx, path, codexLockWait)
	}
	return lockCodexCredential(ctx, path, codexLockWait)
}

// lockPiCredential matches proper-lockfile, which Pi uses on auth.json: a
// directory whose mtime is refreshed while held and whose age marks it stale.
func lockPiCredential(ctx context.Context, path string, wait time.Duration) (func(), error) {
	lockPath := path + ".lock"
	deadline := time.Now().Add(wait)
	for {
		err := os.Mkdir(lockPath, 0o700)
		if err == nil {
			break
		}
		if !errors.Is(err, fs.ErrExist) {
			return nil, ErrCodexUnavailable
		}
		info, statErr := os.Stat(lockPath)
		if statErr == nil {
			if !info.IsDir() {
				return nil, ErrCodexUnavailable
			}
			if time.Since(info.ModTime()) > piLockStale {
				_ = os.Remove(lockPath)
				continue
			}
		}
		if time.Now().After(deadline) {
			return nil, ErrCodexUnavailable
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(codexLockPoll):
		}
	}
	stamp := time.Now()
	_ = os.Chtimes(lockPath, stamp, stamp)
	var mu sync.Mutex
	last := stamp
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(piLockRenew)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case now := <-ticker.C:
				if err := os.Chtimes(lockPath, now, now); err == nil {
					mu.Lock()
					last = now
					mu.Unlock()
				}
			}
		}
	}()
	release := func() {
		close(stop)
		<-done
		mu.Lock()
		held := last
		mu.Unlock()
		info, err := os.Stat(lockPath)
		if err != nil {
			return
		}
		if !info.ModTime().After(held) {
			_ = os.Remove(lockPath)
		}
	}
	return release, nil
}

// lockCodexCredential matches the Codex CLI OAuth refresh lock on auth.json.lock.
func lockCodexCredential(ctx context.Context, path string, wait time.Duration) (func(), error) {
	lockPath := path + ".lock"
	// #nosec G304 -- the operator selects this path; the opened inode is validated below.
	fd, err := unix.Open(lockPath, unix.O_CREAT|unix.O_RDWR|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0o600)
	if err != nil {
		return nil, ErrCodexUnavailable
	}
	deadline := time.Now().Add(wait)
	for {
		err = unix.Flock(fd, unix.LOCK_EX|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			_ = unix.Close(fd)
			return nil, ErrCodexUnavailable
		}
		if time.Now().After(deadline) {
			_ = unix.Close(fd)
			return nil, ErrCodexUnavailable
		}
		select {
		case <-ctx.Done():
			_ = unix.Close(fd)
			return nil, ctx.Err()
		case <-time.After(codexLockPoll):
		}
	}
	return func() {
		_ = unix.Flock(fd, unix.LOCK_UN)
		_ = unix.Close(fd)
	}, nil
}
