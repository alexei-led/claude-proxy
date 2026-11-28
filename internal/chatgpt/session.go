// Package chatgpt manages a single explicitly selected ChatGPT plan registration.
package chatgpt

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"
)

const (
	issuer      = "https://auth.openai.com"
	resource    = "https://api.openai.com/v1"
	tokenURL    = issuer + "/api/accounts/oauth/token"
	planScope   = "chatgpt.tokens.use.direct"
	sessionFile = "registration.json"
)

type registration struct {
	Host, Client, Subject, Access, Refresh string
	Expires                                time.Time
}
type tokenResponse struct {
	Access   string `json:"access_token"`
	Refresh  string `json:"refresh_token"`
	ID       string `json:"id_token"`
	Scope    string `json:"scope"`
	Lifetime int64  `json:"expires_in"`
}

var client = &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
var errLogin = errors.New("ChatGPT authorization required: run claude-proxy codex-login")

func exchange(ctx context.Context, form url.Values) (tokenResponse, error) {
	form.Set("resource", resource)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, errLogin
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := client.Do(req)
	if err != nil {
		return tokenResponse{}, errors.New("ChatGPT token endpoint unavailable")
	}
	defer func() { _ = resp.Body.Close() }()
	var t tokenResponse
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t) != nil || t.Access == "" || t.Refresh == "" || t.Lifetime <= 0 || t.Lifetime > 86400 {
		return tokenResponse{}, errLogin
	}
	return t, nil
}

func (s *registration) apply(t tokenResponse) {
	s.Access = t.Access
	s.Refresh = t.Refresh
	s.Expires = time.Now().Add(time.Duration(t.Lifetime) * time.Second)
}

// locked coordinates independent broker generations through the directory inode.
func locked(ctx context.Context, dir string, fn func(*registration) error) error {
	f, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW, 0) // #nosec G304 -- operator-selected private credential directory.
	if err != nil {
		return errLogin
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return errLogin
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(st.Uid) != os.Getuid() || info.Mode().Perm()&0077 != 0 {
		return errors.New("ChatGPT directory must be private and owned by the current user")
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return errLogin
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	var s registration
	path := filepath.Join(dir, sessionFile)
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0) // #nosec G304 -- fixed name in owned directory.
	if err == nil {
		stat, e := file.Stat()
		if e != nil || !stat.Mode().IsRegular() || stat.Mode().Perm()&0077 != 0 {
			_ = file.Close()
			return errLogin
		}
		err = json.NewDecoder(io.LimitReader(file, 1<<20)).Decode(&s)
		_ = file.Close()
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return errLogin
	}
	return fn(&s)
}

func save(dir string, s *registration) error {
	f, err := os.CreateTemp(dir, ".registration-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	if err = json.NewEncoder(f).Encode(s); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), filepath.Join(dir, sessionFile))
}

// Access returns a plan token, serializing rotating refresh grants across processes.
func Access(ctx context.Context, dir string) (string, error) {
	var access string
	err := locked(ctx, dir, func(s *registration) error {
		if s.Client == "" || s.Subject == "" || s.Access == "" {
			return errLogin
		}
		if time.Until(s.Expires) < time.Minute {
			if s.Refresh == "" {
				return errLogin
			}
			// Consume the rotating grant before sending. If the reply is lost, require
			// a fresh sign-in instead of replaying a possibly consumed token.
			refresh := s.Refresh
			s.Refresh = ""
			if err := save(dir, s); err != nil {
				return err
			}
			// One interrupted agent must not cancel credential rotation for its peers.
			t, err := exchange(context.WithoutCancel(ctx), url.Values{"grant_type": {"refresh_token"}, clientIDField: {s.Client}, "refresh_token": {refresh}})
			if err != nil {
				return err
			}
			if t.Scope != "" && !slices.Contains(strings.Fields(t.Scope), planScope) {
				return errLogin
			}
			s.apply(t)
			if err = save(dir, s); err != nil {
				return err
			}
		}
		access = s.Access
		return nil
	})
	return access, err
}
