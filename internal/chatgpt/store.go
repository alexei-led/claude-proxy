package chatgpt

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const maxCredentialBytes = 1 << 20

// withRegistration pins the checked directory inode for locking and every
// read, temporary-file creation, replacement and sync in the transaction.
func withRegistration(ctx context.Context, path string, exclusive bool, fn func(*os.File, *registration) error) error {
	// #nosec G304 -- explicitly selected account directory, verified after open.
	dir, err := os.OpenFile(path, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return ErrLogin
	}
	defer func() { _ = dir.Close() }()
	if !privateInode(dir, true) {
		return errors.New("ChatGPT account directory must be private and owner-controlled")
	}
	lock := unix.LOCK_SH
	if exclusive {
		lock = unix.LOCK_EX
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err = unix.Flock(int(dir.Fd()), lock|unix.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, unix.EWOULDBLOCK) && !errors.Is(err, unix.EINTR) {
			return ErrUnavailable
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
	s, err := readRegistration(dir)
	if err != nil {
		return err
	}
	return fn(dir, &s)
}
func privateInode(f *os.File, directory bool) bool {
	info, err := f.Stat()
	if err != nil {
		return false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() {
		return false
	}
	if directory {
		return info.IsDir() && info.Mode().Perm() == 0700
	}
	return info.Mode().IsRegular() && (info.Mode().Perm() == 0600 || info.Mode().Perm() == 0400)
}
func readRegistration(dir *os.File) (registration, error) {
	var s registration
	fd, err := unix.Openat(int(dir.Fd()), sessionFile, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if errors.Is(err, unix.ENOENT) {
		return s, nil
	}
	if err != nil {
		return s, ErrLogin
	}
	f := os.NewFile(uintptr(fd), sessionFile)
	defer func() { _ = f.Close() }()
	if !privateInode(f, false) {
		return s, ErrLogin
	}
	b, err := io.ReadAll(io.LimitReader(f, maxCredentialBytes+1))
	if err != nil || len(b) > maxCredentialBytes || json.Unmarshal(b, &s) != nil {
		return registration{}, ErrLogin
	}
	return s, nil
}

func save(dir *os.File, s *registration) error {
	dirfd := int(dir.Fd())
	name := ".registration-" + rand.Text()
	fd, err := unix.Openat(dirfd, name, unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_WRONLY|unix.O_CLOEXEC, 0600)
	if err != nil {
		return ErrUnavailable
	}
	f := os.NewFile(uintptr(fd), name)
	defer func() { _ = unix.Unlinkat(dirfd, name, 0) }()
	if err = json.NewEncoder(f).Encode(s); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return ErrUnavailable
	}
	if err := unix.Renameat(dirfd, name, dirfd, sessionFile); err != nil {
		return ErrUnavailable
	}
	if err := dir.Sync(); err != nil {
		return ErrUnavailable
	}
	return nil
}
