// Package chatgpt manages ChatGPT plan credentials from its own registration
// or from a reused Codex CLI or Pi credential store.
package chatgpt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync/atomic"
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
	EarliestRefresh                        time.Time `json:",omitzero"`
	RetryAfter                             time.Time `json:",omitzero"`
}
type tokenResponse struct {
	Access   string          `json:"access_token"`
	Refresh  string          `json:"refresh_token"`
	ID       string          `json:"id_token"`
	Scope    string          `json:"scope"`
	Lifetime int64           `json:"expires_in"`
	Earliest json.RawMessage `json:"earliest_refresh_at,omitempty"`
}

// Authentication follows the same direct-only transport policy as inference.
var client = &http.Client{
	Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2: true, IdleConnTimeout: 90 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	},
	Timeout:       30 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// ErrLogin means the operator must authorize or reauthorize this account.
var ErrLogin = errors.New("ChatGPT authorization required: run claude-proxy codex-login")

// ErrUnavailable means the selected plan credential service is temporarily unavailable.
var ErrUnavailable = errors.New("ChatGPT credentials temporarily unavailable")

func exchange(ctx context.Context, form url.Values) (tokenResponse, error) {
	form.Set("resource", resource)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return tokenResponse{}, ErrLogin
	}
	req.Header.Set(contentTypeHeader, "application/x-www-form-urlencoded")
	req.GetBody = nil // An OAuth code or rotating grant is single-use.
	// A failed dial or TLS handshake cannot have spent a rotating grant.
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	resp, err := client.Do(req.WithContext(httptrace.WithClientTrace(ctx, trace)))
	if err != nil {
		if !connected.Load() {
			return tokenResponse{}, ErrUnavailable
		}
		// A reply lost after connection establishment has an ambiguous outcome.
		return tokenResponse{}, ErrLogin
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= http.StatusInternalServerError {
		return tokenResponse{}, ErrUnavailable
	}
	var t tokenResponse
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCredentialBytes+1))
	if resp.StatusCode != http.StatusOK || err != nil || len(body) > maxCredentialBytes || json.Unmarshal(body, &t) != nil {
		return tokenResponse{}, ErrLogin
	}
	return t, nil
}

func (t tokenResponse) renewable() bool {
	return t.Access != "" && t.Refresh != "" && t.Lifetime > 0 && t.Lifetime <= 86400
}

func (s *registration) apply(t tokenResponse) {
	s.Access = t.Access
	s.Refresh = t.Refresh
	s.Expires = time.Now().Add(time.Duration(t.Lifetime) * time.Second)
	s.EarliestRefresh = time.Time{}
	s.RetryAfter = time.Time{}
	if raw := bytes.TrimSpace(t.Earliest); len(raw) > 0 {
		var unix int64
		if json.Unmarshal(raw, &unix) == nil && unix > 0 {
			s.EarliestRefresh = time.Unix(unix, 0).UTC()
		} else {
			_ = json.Unmarshal(raw, &s.EarliestRefresh)
		}
	}
}

// Grant binds an access token to the registration that issued it.
type Grant struct {
	Token        string
	HistoryScope string
}

func (s *registration) grant(dir string) Grant {
	digest := sha256.Sum256([]byte(dir + "\x00" + s.Client + "\x00" + s.Subject))
	return Grant{Token: s.Access, HistoryScope: hex.EncodeToString(digest[:16])}
}

// Access returns a plan grant. A shared lock allows ordinary requests to
// proceed concurrently. A renewal re-reads under an exclusive lock because a
// different broker generation may already have renewed the grant.
func Access(ctx context.Context, dir string) (Grant, error) {
	var access Grant
	err := withRegistration(ctx, dir, false, func(_ *os.File, s *registration) error {
		if !s.due(time.Now()) {
			access = s.grant(dir)
		}
		return nil
	})
	if err != nil || access.Token != "" {
		return access, err
	}
	err = withRegistration(ctx, dir, true, func(f *os.File, s *registration) error {
		now := time.Now()
		if !s.due(now) {
			access = s.grant(dir)
			return nil
		}
		if s.Client == "" || s.Subject == "" || s.Refresh == "" {
			return ErrLogin
		}
		if now.Before(s.RetryAfter) || now.Before(s.EarliestRefresh) {
			return ErrUnavailable
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		refresh := s.Refresh
		// Persist a spent marker before sending: an interrupted process must never
		// replay a grant whose exchange may have succeeded.
		s.Refresh = ""
		if err := save(f, s); err != nil {
			return err
		}
		t, err := exchange(context.WithoutCancel(ctx), url.Values{grantTypeField: {"refresh_token"}, clientIDField: {s.Client}, refreshTokenField: {refresh}})
		if errors.Is(err, ErrUnavailable) {
			// Got an explicit throttle/outage or failed before obtaining a connection.
			s.Refresh = refresh
			s.RetryAfter = time.Now().Add(15 * time.Second)
			if e := save(f, s); e != nil {
				return e
			}
			if time.Now().Before(s.Expires) {
				access = s.grant(dir)
				return nil
			}
		}
		if err != nil {
			return err
		}
		if !t.renewable() || (t.Scope != "" && !slices.Contains(strings.Fields(t.Scope), planScope)) {
			return ErrLogin
		}
		s.apply(t)
		if err := save(f, s); err != nil {
			return err
		}
		access = s.grant(dir)
		return nil
	})
	return access, err
}
func (s *registration) due(now time.Time) bool {
	if s.Client == "" || s.Subject == "" || s.Access == "" || !now.Before(s.Expires) {
		return true
	}
	return !now.Add(time.Minute).Before(s.Expires) && !now.Before(s.EarliestRefresh) && !now.Before(s.RetryAfter)
}
