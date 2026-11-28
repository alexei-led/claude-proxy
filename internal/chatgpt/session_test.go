package chatgpt

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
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
	if err := save(dir, &registration{Access: "old-access", Refresh: "old-refresh", Client: testClientID, Subject: "sub"}); err != nil {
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
			if err != nil || access != "new-access" {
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
	for _, deny := range []bool{false, true} {
		t.Run(fmt.Sprintf("deny=%t", deny), func(t *testing.T) {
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
				claims, _ := json.Marshal(map[string]any{"iss": issuer, "aud": testClientID, "sub": "subject", "exp": time.Now().Add(time.Hour).Unix(), "nonce": p.Get("nonce")})
				object, e := signer.Sign(claims)
				if e != nil {
					return nil, e
				}
				token, e := object.CompactSerialize()
				if e != nil {
					return nil, e
				}
				scope := planScope
				if deny {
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
			if deny && err == nil || !deny && (err != nil || access != "demo-access") {
				t.Fatalf("account access: %v", err)
			}
		})
	}
}
