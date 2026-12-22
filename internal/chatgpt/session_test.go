package chatgpt

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

const testGrant = "demo-refresh-grant"
const testSubject = "subject"
const testClientID = "oaiapp_demo"

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func jsonReply(v any) (*http.Response, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(string(b)))}, nil
}
func fakeIdentityService(t *testing.T, f transportFunc) {
	t.Helper()
	previous := client
	client = &http.Client{Transport: f, Timeout: 3 * time.Second}
	t.Cleanup(func() { client = previous })
}
func TestRefreshSharesRotatingGrant(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "account")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := withRegistration(t.Context(), dir, true, func(f *os.File, _ *registration) error {
		return save(f, &registration{Access: "old-access", Refresh: "old-refresh", Client: testClientID, Subject: "sub"})
	}); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	fakeIdentityService(t, func(r *http.Request) (*http.Response, error) {
		calls.Add(1)
		if r.URL.String() != tokenURL || r.FormValue("refresh_token") != "old-refresh" || r.FormValue("resource") != resource {
			t.Error("unexpected refresh grant")
		}
		return jsonReply(tokenResponse{Access: "new-access", Refresh: "new-refresh", Lifetime: 3600})
	})
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			access, err := Access(t.Context(), dir)
			if err != nil || access.Token != "new-access" {
				t.Errorf("refresh: %v", err)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d", calls.Load())
	}
}
func TestLoginAndPlanPermission(t *testing.T) {
	for _, scenario := range []string{"granted", "denied", "wrong nonce", "wrong audience"} {
		t.Run(scenario, func(t *testing.T) {
			deny := scenario != "granted"
			dir := filepath.Join(t.TempDir(), "account")
			privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
			if err != nil {
				t.Fatal(err)
			}
			signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: privateKey}, nil)
			if err != nil {
				t.Fatal(err)
			}
			params := make(chan url.Values, 1)
			fakeIdentityService(t, func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/.well-known/jwks.json" {
					return jsonReply(jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &privateKey.PublicKey, Use: "sig", Algorithm: "RS256"}}})
				}
				p := <-params
				if r.URL.String() != tokenURL || r.FormValue(clientIDField) != testClientID || r.FormValue("redirect_uri") != p.Get("redirect_uri") || oauth2.S256ChallengeFromVerifier(r.FormValue("code_verifier")) != p.Get("code_challenge") {
					t.Error("exchange does not match browser authorization")
				}
				nonce, aud := p.Get("nonce"), testClientID
				if scenario == "wrong nonce" {
					nonce = "unrelated"
				}
				if scenario == "wrong audience" {
					aud = "other-app"
				}
				claims, _ := json.Marshal(map[string]any{"iss": issuer, "aud": aud, "sub": testSubject, "exp": time.Now().Add(time.Hour).Unix(), "nonce": nonce})
				object, e := signer.Sign(claims)
				if e != nil {
					return nil, e
				}
				token, e := object.CompactSerialize()
				if e != nil {
					return nil, e
				}
				scope := planScope
				if scenario == "denied" {
					scope = "openid"
				}
				return jsonReply(tokenResponse{ID: token, Access: "demo-access", Refresh: "demo-refresh", Scope: scope, Lifetime: 3600})
			})
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			reader, writer := io.Pipe()
			defer func() { _ = reader.Close() }()
			done := make(chan error, 1)
			go func() { done <- Login(ctx, dir, writer); _ = writer.Close() }()
			line, err := bufio.NewReader(reader).ReadString('\n')
			if err != nil {
				t.Fatal(err)
			}
			auth, err := url.Parse(strings.TrimSpace(strings.TrimPrefix(line, "Continue with ChatGPT: ")))
			if err != nil {
				t.Fatal(err)
			}
			p := auth.Query()
			hostID, parseErr := uuid.Parse(p.Get("ext_agent_host_id"))
			if parseErr != nil || hostID.Version() != 4 || hostID.URN() != p.Get("ext_agent_host_id") {
				t.Fatal("invalid host registration URI")
			}
			if p.Get(clientIDField) != initialClient || p.Get("code_challenge_method") != "S256" {
				t.Fatal("invalid authorization request")
			}
			params <- p
			callback := p.Get("redirect_uri") + "?" + url.Values{"state": {p.Get("state")}, "code": {"demo-code"}, clientIDField: {testClientID}}.Encode()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, callback, nil)
			if err != nil {
				t.Fatal(err)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			_ = resp.Body.Close()
			err = <-done
			if (err != nil) != deny {
				t.Fatalf("login: %v", err)
			}
			access, err := Access(ctx, dir)
			if deny && err == nil || !deny && (err != nil || access.Token != "demo-access") {
				t.Fatalf("account access: %v", err)
			}
		})
	}
}

func TestRefreshAdmissionFailurePreservesGrant(t *testing.T) {
	for _, status := range []int{
		http.StatusRequestTimeout, http.StatusTooManyRequests, http.StatusInternalServerError,
		http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout,
	} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "account")
			if err := os.Mkdir(dir, 0700); err != nil {
				t.Fatal(err)
			}
			if err := withRegistration(t.Context(), dir, true, func(f *os.File, s *registration) error {
				s.Client = testClientID
				s.Subject = testSubject
				s.Access = "valid"
				s.Refresh = testGrant
				s.Expires = time.Now().Add(30 * time.Second)
				return save(f, s)
			}); err != nil {
				t.Fatal(err)
			}
			var calls int
			fakeIdentityService(t, func(*http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: status, Body: http.NoBody}, nil
			})
			for range 3 {
				value, err := Access(t.Context(), dir)
				if err != nil || value.Token != "valid" {
					t.Fatalf("unexpired access during outage: %v", err)
				}
			}
			if calls != 1 {
				t.Fatalf("outage sent %d requests", calls)
			}
			if err := withRegistration(t.Context(), dir, false, func(_ *os.File, s *registration) error {
				if s.Refresh != testGrant {
					t.Error("lost grant on a temporary status")
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRefreshAmbiguousFailureDoesNotReplay(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "account")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := withRegistration(t.Context(), dir, true, func(f *os.File, s *registration) error {
		s.Client = testClientID
		s.Subject = testSubject
		s.Access = "expired"
		s.Refresh = testGrant
		return save(f, s)
	}); err != nil {
		t.Fatal(err)
	}
	var calls int
	fakeIdentityService(t, func(r *http.Request) (*http.Response, error) {
		calls++
		httptrace.ContextClientTrace(r.Context()).GotConn(httptrace.GotConnInfo{})
		return nil, io.ErrUnexpectedEOF
	})
	for range 2 {
		if _, err := Access(t.Context(), dir); !errors.Is(err, ErrLogin) {
			t.Fatalf("ambiguous refresh: %v", err)
		}
	}
	if calls != 1 {
		t.Fatal("ambiguous rotating grant replayed")
	}
}
func TestRefreshWindow(t *testing.T) {
	for _, raw := range []string{`"2030-01-01T01:02:03Z"`, `1893459723`} {
		var s registration
		s.apply(tokenResponse{Access: "a", Refresh: "r", Lifetime: 25, Earliest: json.RawMessage(raw)})
		s.Client = testClientID
		s.Subject = testSubject
		now := time.Unix(1893459723-10, 0)
		s.Expires = now.Add(30 * time.Second)
		if s.EarliestRefresh.Unix() != 1893459723 || s.due(now) || !s.due(now.Add(11*time.Second)) {
			t.Fatal("ignored server's earliest refresh time")
		}
	}
}

func TestCredentialStoreValidation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "account")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, sessionFile)
	if err := os.WriteFile(path, []byte("{} trailing data"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Access(t.Context(), dir); !errors.Is(err, ErrLogin) {
		t.Fatalf("malformed record: %v", err)
	}
	if err := withRegistration(t.Context(), dir, false, func(*os.File, *registration) error { t.Fatal("unvalidated record reached caller"); return nil }); err == nil {
		t.Fatal("accepted malformed record")
	}
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- fixture intentionally exercises rejection of broadly readable credentials.
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if err := withRegistration(t.Context(), dir, false, func(*os.File, *registration) error { t.Fatal("public credential file reached caller"); return nil }); err == nil {
		t.Fatal("accepted broadly readable record")
	}
}

func TestHistoryScopeFollowsRegistration(t *testing.T) {
	s := registration{Client: testClientID, Subject: testSubject, Access: "first"}
	scope := s.grant("personal").HistoryScope
	s.Access = "rotated"
	if scope == "" || s.grant("personal").HistoryScope != scope || s.grant("work").HistoryScope == scope {
		t.Fatal("scope must survive refresh and distinguish account directories")
	}
	s.Subject = "other"
	if s.grant("personal").HistoryScope == scope {
		t.Fatal("scope survived an account change")
	}
}
