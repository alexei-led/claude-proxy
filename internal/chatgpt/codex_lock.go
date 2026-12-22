package chatgpt

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	codexLockWait = 10 * time.Second
	codexLockPoll = 20 * time.Millisecond
	piLockStale   = 30 * time.Second
	// proper-lockfile renews at half its stale threshold, which Pi leaves at
	// the 10s default; renewing at the threshold itself invites a false stale.
	piLockRenew = 5 * time.Second
)

// piStaleLockOpened is a variable so a test can hold one contender between
// seeing a stale lock and breaking it.
var piStaleLockOpened = func() {}

func lockCredential(ctx context.Context, path string, format codexFormat, wait time.Duration) (func(), error) {
	if format == piAuthFormat {
		return lockPiCredential(ctx, path, wait)
	}
	return lockCodexCredential(ctx, path, wait)
}

// lockPiCredential matches proper-lockfile, which Pi uses on auth.json: a
// directory whose mtime is refreshed while held and whose age marks it stale.
//
// Proxy processes additionally hold a flock on the directory inode while they
// remove it, so only one of them can break or release a given lock. Pi takes no
// such flock and cannot be excluded: if it judges the same lock stale at the
// same moment, or our holder is suspended past the threshold, its rmdir can
// still remove a fresh lock and leave two owners.
func lockPiCredential(ctx context.Context, path string, wait time.Duration) (func(), error) {
	lockPath := path + ".lock"
	deadline := time.Now().Add(wait)
	var owned *os.File
	var held os.FileInfo
	var stamp time.Time
	for {
		err := os.Mkdir(lockPath, 0o700)
		switch {
		case err == nil:
			stamp = time.Now()
			_ = os.Chtimes(lockPath, stamp, stamp)
			if owned, held, err = confirmPiLock(lockPath); err != nil {
				_ = os.Remove(lockPath)
				return nil, ErrCodexUnavailable
			}
		case !errors.Is(err, fs.ErrExist):
			return nil, ErrCodexUnavailable
		default:
			info, statErr := os.Stat(lockPath)
			if statErr == nil {
				if !info.IsDir() {
					return nil, ErrCodexUnavailable
				}
				if time.Since(info.ModTime()) > piLockStale && breakStalePiLock(lockPath) {
					continue
				}
			}
		}
		if owned != nil {
			break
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
				info, statErr := os.Stat(lockPath)
				if statErr != nil || !sameFile(info, held) {
					// Pi reclaimed the lock; stop touching its directory.
					return
				}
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
		defer func() { _ = owned.Close() }()
		mu.Lock()
		lastRenewal := last
		mu.Unlock()
		// A contender holding the flock judged this lock stale and owns removal.
		if !flockDirectory(owned) {
			return
		}
		info, err := os.Stat(lockPath)
		if err != nil || !sameFile(info, held) {
			return
		}
		if !info.ModTime().After(lastRenewal) {
			_ = os.Remove(lockPath)
		}
	}
	return release, nil
}

// confirmPiLock opens the lock directory just created and checks that the path
// still names it. A nil file without an error means another contender replaced it.
func confirmPiLock(lockPath string) (*os.File, os.FileInfo, error) {
	// Keep the acquired directory open: its inode cannot be recycled while the
	// descriptor is held, so a replacement directory always compares unequal.
	owned, err := openLockDirectory(lockPath)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, err
	}
	held, err := owned.Stat()
	if err != nil {
		_ = owned.Close()
		return nil, nil, err
	}
	if info, err := os.Stat(lockPath); err != nil || !sameFile(info, held) {
		_ = owned.Close()
		return nil, nil, nil //nolint:nilerr // Already replaced; the caller waits again.
	}
	return owned, held, nil
}

// breakStalePiLock removes a stale lock only while this contender holds the
// flock on its inode and the path still names that same, still stale, inode.
func breakStalePiLock(lockPath string) bool {
	dir, err := openLockDirectory(lockPath)
	if err != nil {
		return false
	}
	defer func() { _ = dir.Close() }()
	piStaleLockOpened()
	if !flockDirectory(dir) {
		return false
	}
	held, err := dir.Stat()
	if err != nil {
		return false
	}
	info, err := os.Stat(lockPath)
	if err != nil || !sameFile(info, held) || time.Since(info.ModTime()) <= piLockStale {
		return false
	}
	return os.Remove(lockPath) == nil
}

func openLockDirectory(path string) (*os.File, error) {
	// #nosec G304 -- the lock path is derived from the validated credential file.
	return os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
}

// flockDirectory takes the flock without waiting; closing dir releases it.
func flockDirectory(dir *os.File) bool {
	return unix.Flock(int(dir.Fd()), unix.LOCK_EX|unix.LOCK_NB) == nil // #nosec G115 -- a file descriptor fits an int.
}

// sameFile reports whether info still names the held lock directory.
func sameFile(info, held os.FileInfo) bool {
	a, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false
	}
	b, ok := held.Sys().(*syscall.Stat_t)
	return ok && a.Dev == b.Dev && a.Ino == b.Ino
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
