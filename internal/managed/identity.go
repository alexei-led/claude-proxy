// Package managed owns same-user broker discovery and client-process lifetimes.
package managed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"syscall"
	"time"

	"github.com/alexei-led/claude-proxy/internal/relay"
)

type location struct {
	config         string
	executable     string
	executableHash [32]byte
	directory      string
	profileID      string
	identity       string // serving generation, not the fixed control identity
	controlID      string
	socket         string
	lock           string
	log            string
}

func fixedLocation(path string) (location, error) {
	absolute, err := filepath.Abs(path)
	if err != nil {
		return location{}, errors.New("cannot resolve selected configuration")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(absolute))
	if err != nil {
		return location{}, errors.New("cannot resolve selected configuration")
	}
	absolute = filepath.Join(parent, filepath.Base(absolute))
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		base, err = os.UserCacheDir()
		if err != nil {
			return location{}, errors.New("private runtime directory is unavailable")
		}
	}
	if !filepath.IsAbs(base) {
		return location{}, errors.New("runtime parent must be absolute")
	}
	directory := filepath.Join(base, "claude-proxy")
	if err := privateDirectory(directory); err != nil {
		return location{}, err
	}
	key := sha256.Sum256([]byte("fixed-endpoint-v1\x00" + absolute))
	id := hex.EncodeToString(key[:16])
	loc := location{config: absolute, directory: directory, profileID: id}.withControl(id)
	if len(loc.socket) > 100 {
		return location{}, errors.New("runtime path is too long; select a short XDG_RUNTIME_DIR")
	}
	return loc, nil
}

func (loc location) withControl(id string) location {
	loc.controlID = id
	loc.socket = filepath.Join(loc.directory, id+".sock")
	loc.lock = filepath.Join(loc.directory, id+".lock")
	loc.log = filepath.Join(loc.directory, id+".log")
	return loc
}

func locate(path string, config *relay.Config) (location, error) {
	loc, err := fixedLocation(path)
	if err != nil {
		return location{}, err
	}
	executable, err := os.Executable()
	if err != nil {
		return location{}, errors.New("cannot identify installed executable")
	}
	loc.executable, err = filepath.EvalSymlinks(executable)
	if err != nil {
		return location{}, errors.New("installed executable is unavailable")
	}
	// #nosec G304 -- Hash the current executable, never a network-selected path.
	file, err := os.Open(loc.executable)
	if err != nil {
		return location{}, errors.New("installed executable is unavailable")
	}
	hash := sha256.New()
	_, err = io.Copy(hash, file)
	_ = file.Close()
	if err != nil {
		return location{}, errors.New("cannot identify installed executable")
	}
	if config.ManagedFixedEndpoint() {
		copy(loc.executableHash[:], hash.Sum(nil))
		loc.identity = loc.fixedGeneration(config)
		return loc, nil
	}
	// Keep the default generation name compatible with earlier releases.
	fingerprint := config.Fingerprint()
	_, _ = hash.Write([]byte(loc.config))
	_, _ = hash.Write(fingerprint[:])
	loc.identity = hex.EncodeToString(hash.Sum(nil)[:16])
	return loc.withControl(loc.identity), nil
}

func (loc location) fixedGeneration(config *relay.Config) string {
	hash := sha256.New()
	_, _ = hash.Write(loc.executableHash[:])
	_, _ = hash.Write([]byte(loc.controlID))
	fingerprint := config.Fingerprint()
	_, _ = hash.Write(fingerprint[:])
	return hex.EncodeToString(hash.Sum(nil)[:16])
}

func privateDirectory(path string) error {
	// #nosec G703 -- The operator selects the runtime parent; the broker directory is owner-validated.
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return errors.New("cannot prepare private runtime parent")
	}
	// #nosec G703 -- Create only the selected private runtime directory.
	if err := os.Mkdir(path, 0o700); err != nil && !errors.Is(err, os.ErrExist) {
		return errors.New("cannot create private runtime directory")
	}
	// #nosec G703 -- Inspect the selected runtime directory without following a final symlink.
	info, err := os.Lstat(path)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0o700 {
		return errors.New("unsafe runtime directory")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(stat.Uid) != int64(os.Getuid()) {
		return errors.New("runtime directory has a different owner")
	}
	return nil
}

func acquire(ctx context.Context, path string) (*os.File, error) {
	// #nosec G304 -- This is an owned runtime path; validate the opened inode.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, errors.New("cannot open broker startup lock")
	}
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		_ = file.Close()
		return nil, errors.New("unsafe broker startup lock")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int64(stat.Uid) != int64(os.Getuid()) {
		_ = file.Close()
		return nil, errors.New("broker lock has a different owner")
	}
	for {
		err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return file, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EAGAIN) {
			_ = file.Close()
			return nil, errors.New("cannot acquire broker startup lock")
		}
		if err := pause(ctx, 25*time.Millisecond); err != nil {
			_ = file.Close()
			return nil, err
		}
	}
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return errors.New("managed proxy startup canceled or timed out")
	case <-timer.C:
		return nil
	}
}
