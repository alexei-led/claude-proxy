package chatgpt

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	codexTestAccount = "account-test"
	codexTestRefresh = "refresh-old"
	// #nosec G101 -- test value.
	codexTestRefreshNew = "refresh-new"
	// #nosec G101 -- test value.
	codexTestAccessNew = "access-new"
	piSelection        = "openai-codex-work"
	oauthType          = "oauth"
	authModeField      = "auth_mode"
	tokensField        = "tokens"
	accessTokenField   = "access_token"
	accessField        = "access"
	accountField       = "accountId"
	apiKeyType         = "api_key"
	expiresField       = "expires"
	issuerField        = "issuer"
	keepKey            = "keep-me"
	otherEntry         = "other"
	typeField          = "type"
)

func codexJWT(t *testing.T, account string, expires time.Time) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"exp":                         expires.Unix(),
		"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": account},
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." +
		base64.RawURLEncoding.EncodeToString(claims) + ".signature"
}

func piStore(t *testing.T, path, access string, expires time.Time) {
	t.Helper()
	piStoreWith(t, path, access, codexTestRefresh, expires)
}

func piStoreWith(t *testing.T, path, access, refresh string, expires time.Time) {
	t.Helper()
	document := map[string]any{
		piSelection: map[string]any{
			typeField: oauthType, accessField: access, refreshField: refresh,
			expiresField: expires.UnixMilli(), accountField: codexTestAccount,
		},
		otherEntry: map[string]any{typeField: apiKeyType, "key": keepKey},
	}
	writeDocument(t, path, document)
}

func codexStore(t *testing.T, path, access, refresh string) {
	t.Helper()
	writeDocument(t, path, map[string]any{
		authModeField:    "chatgpt",
		"OPENAI_API_KEY": nil,
		"last_refresh":   "2026-01-01T00:00:00.000000Z",
		tokensField: map[string]any{
			"id_token": "old-id", accessTokenField: access, refreshTokenField: refresh,
			"account_id":       codexTestAccount,
			"oauth_provenance": map[string]string{"client_id": codexClientID},
		},
	})
}

func writeDocument(t *testing.T, path string, document map[string]any) {
	t.Helper()
	body, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, body, 0o600); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) []byte {
	t.Helper()
	// #nosec G304 -- a test fixture path.
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return body
}

func readDocument(t *testing.T, path string) map[string]json.RawMessage {
	t.Helper()
	// #nosec G304 -- a test fixture path.
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err = json.Unmarshal(body, &document); err != nil {
		t.Fatal(err)
	}
	return document
}

func fakeCodexTokenService(t *testing.T, respond transportFunc) {
	t.Helper()
	previousClient, previousURL := client, codexTokenEndpoint
	client = &http.Client{Transport: respond, Timeout: 3 * time.Second}
	codexTokenEndpoint = "https://token.test/oauth" // #nosec G101 -- test endpoint.
	t.Cleanup(func() {
		client, codexTokenEndpoint = previousClient, previousURL
	})
}

func tokenResponseBody(t *testing.T, account string, lifetime time.Duration) func(*http.Request) (*http.Response, error) {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		accessTokenField:  codexJWT(t, account, time.Now().Add(lifetime)),
		refreshTokenField: codexTestRefreshNew,
		"id_token":        "new-id",
		"expires_in":      int64(lifetime / time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{contentTypeHeader: {jsonMediaType}},
			Body:       io.NopCloser(strings.NewReader(string(body))),
		}, nil
	}
}

func TestCodexSourceReadsBothStores(t *testing.T) {
	for _, store := range []struct {
		name, credential string
		write            func(*testing.T, string)
	}{
		{"pi", piSelection, func(t *testing.T, path string) {
			piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)), time.Now().Add(time.Hour))
		}},
		{"codex cli", "", func(t *testing.T, path string) {
			codexStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)), codexTestRefresh)
		}},
	} {
		t.Run(store.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth.json")
			store.write(t, path)
			fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
				t.Fatal("a valid access token must not refresh")
				return nil, errors.New("unexpected refresh")
			})
			source, err := NewCodexSource(path, store.credential)
			if err != nil {
				t.Fatal(err)
			}
			grant, err := source.Access(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if grant.Token == "" || grant.AccountID != codexTestAccount || grant.HistoryScope == "" {
				t.Fatalf("unexpected grant: %+v", grant)
			}
		})
	}
}

func TestCodexRefreshPersistsRotatedGrant(t *testing.T) {
	t.Run("pi", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		selection := piSelection
		piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
		respond := tokenResponseBody(t, codexTestAccount, 10*24*time.Hour) //nolint:bodyclose // The code under test closes the response.
		fakeCodexTokenService(t, func(r *http.Request) (*http.Response, error) {
			if r.URL.String() != "https://token.test/oauth" || r.FormValue("grant_type") != "refresh_token" ||
				r.FormValue("client_id") != codexClientID || r.FormValue("refresh_token") != codexTestRefresh || r.FormValue("resource") != "" {
				t.Error("unexpected refresh request")
			}
			return respond(r)
		})
		source, err := NewCodexSource(path, selection)
		if err != nil {
			t.Fatal(err)
		}
		grant, err := source.Access(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if grant.Token == "" {
			t.Fatal("missing renewed access token")
		}
		document := readDocument(t, path)
		var entry struct {
			Access  string `json:"access"`
			Refresh string `json:"refresh"`
			Expires int64  `json:"expires"`
			Account string `json:"accountId"`
			Type    string `json:"type"`
		}
		if err = json.Unmarshal(document[selection], &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Access == "" || entry.Refresh != "refresh-new" || entry.Account != codexTestAccount || entry.Type != oauthType || time.UnixMilli(entry.Expires).Before(time.Now()) {
			t.Fatalf("rotated entry = %+v", entry)
		}
		var other struct {
			Type string `json:"type"`
			Key  string `json:"key"`
		}
		if err = json.Unmarshal(document[otherEntry], &other); err != nil || other.Type != apiKeyType || other.Key != keepKey {
			t.Fatalf("unrelated Pi entry changed: %s", document[otherEntry])
		}
		if info, statErr := os.Stat(path); statErr != nil || info.Mode().Perm() != 0o600 {
			t.Fatal("rewritten credential is not private")
		}
	})
	t.Run("codex cli", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		codexStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), codexTestRefresh)
		respond := tokenResponseBody(t, codexTestAccount, 10*24*time.Hour) //nolint:bodyclose // The code under test closes the response.
		fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
			return respond(nil)
		})
		source, err := NewCodexSource(path, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = source.Access(t.Context()); err != nil {
			t.Fatal(err)
		}
		document := readDocument(t, path)
		var tokens struct {
			Access  string `json:"access_token"`
			Refresh string `json:"refresh_token"`
			ID      string `json:"id_token"`
			Account string `json:"account_id"`
		}
		if err = json.Unmarshal(document[tokensField], &tokens); err != nil {
			t.Fatal(err)
		}
		if tokens.Access == "" || tokens.Refresh != "refresh-new" || tokens.ID != "new-id" || tokens.Account != codexTestAccount {
			t.Fatalf("rotated Codex tokens = %+v", tokens)
		}
		if string(document["OPENAI_API_KEY"]) != "null" || !strings.Contains(string(document["last_refresh"]), "T") {
			t.Fatal("unrelated Codex fields changed")
		}
	})
}

func TestCodexRefreshSharesOneRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	var calls atomic.Int32
	respond := tokenResponseBody(t, codexTestAccount, 10*24*time.Hour) //nolint:bodyclose // The code under test closes the response.
	fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return respond(nil)
	})
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, accessErr := source.Access(t.Context()); accessErr != nil {
				t.Errorf("access: %v", accessErr)
			}
		})
	}
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d", calls.Load())
	}
}

func shortRotationWait(t *testing.T) {
	t.Helper()
	previous := codexRotationWait
	codexRotationWait = 20 * time.Millisecond
	t.Cleanup(func() { codexRotationWait = previous })
}

func TestCodexRefreshFailures(t *testing.T) {
	shortRotationWait(t)
	cases := []struct {
		name    string
		status  int
		body    string
		expires time.Duration
		want    error
	}{
		{"rejected grant", http.StatusBadRequest, `{"error":"invalid_grant"}`, -time.Minute, ErrCodexCredentials},
		{"request timeout after expiry", http.StatusRequestTimeout, `{}`, -time.Minute, ErrCodexUnavailable},
		{"throttled after expiry", http.StatusTooManyRequests, `{}`, -time.Minute, ErrCodexUnavailable},
		{"missing fields", http.StatusOK, `{"access_token":"short"}`, -time.Minute, ErrCodexCredentials},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth.json")
			selection := piSelection
			expires := time.Now().Add(tc.expires)
			piStore(t, path, codexJWT(t, codexTestAccount, expires), expires)
			before := readFile(t, path)
			fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
				return &http.Response{
					StatusCode: tc.status,
					Header:     http.Header{contentTypeHeader: {jsonMediaType}},
					Body:       io.NopCloser(strings.NewReader(tc.body)),
				}, nil
			})
			source, err := NewCodexSource(path, selection)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = source.Access(t.Context()); !errors.Is(err, tc.want) {
				t.Fatalf("error = %v, want %v", err, tc.want)
			}
			after := readFile(t, path)
			if string(after) != string(before) {
				t.Fatal("failed refresh changed the credential")
			}
		})
	}
	t.Run("rejected grant serves valid token", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		selection := piSelection
		access := codexJWT(t, codexTestAccount, time.Now().Add(time.Minute))
		piStore(t, path, access, time.Now().Add(time.Minute))
		before := readFile(t, path)
		fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{contentTypeHeader: {jsonMediaType}},
				Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
			}, nil
		})
		source, err := NewCodexSource(path, selection)
		if err != nil {
			t.Fatal(err)
		}
		grant, err := source.Access(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if grant.Token != access {
			t.Fatal("the still-valid token was not served")
		}
		if string(readFile(t, path)) != string(before) {
			t.Fatal("failed refresh changed the credential")
		}
	})
	t.Run("different account is persisted", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		selection := piSelection
		piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
		fakeCodexTokenService(t, tokenResponseBody(t, "other-account", time.Hour)) //nolint:bodyclose // The code under test closes the response.
		source, err := NewCodexSource(path, selection)
		if err != nil {
			t.Fatal(err)
		}
		grant, err := source.Access(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if grant.AccountID != "other-account" {
			t.Fatalf("account = %q", grant.AccountID)
		}
		var entry struct {
			Account string `json:"accountId"`
		}
		if err = json.Unmarshal(readDocument(t, path)[selection], &entry); err != nil {
			t.Fatal(err)
		}
		if entry.Account != "other-account" {
			t.Fatalf("persisted account = %q", entry.Account)
		}
	})
	t.Run("read only uses token until expiry", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		selection := piSelection
		access := codexJWT(t, codexTestAccount, time.Now().Add(time.Minute))
		piStore(t, path, access, time.Now().Add(time.Minute))
		if err := os.Chmod(path, 0o400); err != nil {
			t.Fatal(err)
		}
		fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("a read-only credential must not refresh")
			return nil, errors.New("unexpected refresh")
		})
		source, err := NewCodexSource(path, selection)
		if err != nil {
			t.Fatal(err)
		}
		grant, err := source.Access(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		if grant.Token != access {
			t.Fatal("read-only credential was not served")
		}
	})
	t.Run("read only after expiry", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		selection := piSelection
		expires := time.Now().Add(-time.Minute)
		piStore(t, path, codexJWT(t, codexTestAccount, expires), expires)
		if err := os.Chmod(path, 0o400); err != nil {
			t.Fatal(err)
		}
		fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
			t.Fatal("a read-only credential must not refresh")
			return nil, errors.New("unexpected refresh")
		})
		source, err := NewCodexSource(path, selection)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = source.Access(t.Context()); !errors.Is(err, ErrCodexCredentials) {
			t.Fatalf("expired read-only error = %v", err)
		}
	})
}

func TestCodexSourceRejectsUnsafeStores(t *testing.T) {
	cases := []struct {
		name, selection string
		document        func(*testing.T) map[string]any
	}{
		{"world readable", "", func(t *testing.T) map[string]any {
			return map[string]any{authModeField: chatgptAuthMode, tokensField: map[string]any{accessTokenField: codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)), refreshTokenField: codexTestRefresh}}
		}},
		{"wrong client", "", func(t *testing.T) map[string]any {
			return map[string]any{authModeField: chatgptAuthMode, tokensField: map[string]any{accessTokenField: codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)), refreshTokenField: codexTestRefresh, "oauth_provenance": map[string]string{"client_id": "other-client"}}}
		}},
		{"missing pi key", piSelection, func(*testing.T) map[string]any {
			return map[string]any{"openai-codex": map[string]any{typeField: oauthType}}
		}},
		{"pi key on codex store", piSelection, func(t *testing.T) map[string]any {
			return map[string]any{authModeField: chatgptAuthMode, tokensField: map[string]any{accessTokenField: codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)), refreshTokenField: codexTestRefresh}}
		}},
		{"incomplete pi entry", piSelection, func(t *testing.T) map[string]any {
			return map[string]any{piSelection: map[string]any{typeField: oauthType, accessField: codexJWT(t, codexTestAccount, time.Now().Add(time.Hour))}}
		}},
		{"api key login", "", func(*testing.T) map[string]any {
			return map[string]any{authModeField: "apikey"}
		}},
		{"no access token", "", func(*testing.T) map[string]any {
			return map[string]any{authModeField: chatgptAuthMode, tokensField: map[string]any{refreshTokenField: codexTestRefresh}}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth.json")
			mode := os.FileMode(0o600)
			if tc.name == "world readable" {
				mode = 0o644
			}
			body, err := json.Marshal(tc.document(t))
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, body, mode); err != nil {
				t.Fatal(err)
			}
			if _, err = NewCodexSource(path, tc.selection); err == nil {
				t.Fatal("unsafe or incomplete store accepted")
			}
		})
	}
	t.Run("symlink", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "target.json")
		codexStore(t, target, codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)), codexTestRefresh)
		link := filepath.Join(t.TempDir(), "auth.json")
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if _, err := NewCodexSource(link, ""); err == nil {
			t.Fatal("symlinked credential accepted")
		}
	})
}

func TestPiStaleLockIsReplaced(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	lockPath := path + ".lock"
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	respond := tokenResponseBody(t, codexTestAccount, time.Hour) //nolint:bodyclose // The code under test closes the response.
	fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
		return respond(nil)
	})
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = source.Access(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Stat(lockPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatal("stale lock was not released")
	}
}

func TestCodexRefreshWithoutRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	body, err := json.Marshal(map[string]any{
		accessTokenField: codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)),
		"expires_in":     int64(time.Hour / time.Second),
	})
	if err != nil {
		t.Fatal(err)
	}
	fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{contentTypeHeader: {jsonMediaType}},
			Body:       io.NopCloser(strings.NewReader(string(body))),
		}, nil
	})
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = source.Access(t.Context()); err != nil {
		t.Fatal(err)
	}
	var entry struct {
		Refresh string `json:"refresh"`
	}
	if err = json.Unmarshal(readDocument(t, path)[selection], &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Refresh != codexTestRefresh {
		t.Fatalf("refresh = %q, want the previous token", entry.Refresh)
	}
}

func TestCodexRefreshOutageFallsBack(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	selection := piSelection
	access := codexJWT(t, codexTestAccount, time.Now().Add(time.Minute))
	piStore(t, path, access, time.Now().Add(time.Minute))
	var calls atomic.Int32
	fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
		calls.Add(1)
		return &http.Response{
			StatusCode: http.StatusTooManyRequests,
			Header:     http.Header{contentTypeHeader: {jsonMediaType}},
			Body:       io.NopCloser(strings.NewReader(`{}`)),
		}, nil
	})
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		grant, accessErr := source.Access(t.Context())
		if accessErr != nil {
			t.Fatal(accessErr)
		}
		if grant.Token != access {
			t.Fatal("the still-valid token was not served")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want one within the cooldown", calls.Load())
	}
}

func TestCodexRefreshReusesConcurrentRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	peerAccess := codexJWT(t, codexTestAccount, time.Now().Add(time.Hour))
	fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
		piStoreWith(t, path, peerAccess, "refresh-peer", time.Now().Add(time.Hour))
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{contentTypeHeader: {jsonMediaType}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
		}, nil
	})
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := source.Access(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if grant.Token != peerAccess {
		t.Fatal("the concurrently rotated grant was not reused")
	}
}

func TestCodexRefreshTransportClassification(t *testing.T) {
	shortRotationWait(t)
	t.Run("lost reply after connect", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		expires := time.Now().Add(-time.Minute)
		piStore(t, path, codexJWT(t, codexTestAccount, expires), expires)
		previousClient, previousURL := client, codexTokenEndpoint
		client = &http.Client{Timeout: 3 * time.Second}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if hijacker, ok := w.(http.Hijacker); ok {
				if conn, _, err := hijacker.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		codexTokenEndpoint = server.URL
		t.Cleanup(func() {
			server.Close()
			client, codexTokenEndpoint = previousClient, previousURL
		})
		source, err := NewCodexSource(path, piSelection)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = source.Access(t.Context()); !errors.Is(err, ErrCodexCredentials) {
			t.Fatalf("error = %v, want ErrCodexCredentials", err)
		}
	})
	t.Run("refused before connect", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "auth.json")
		expires := time.Now().Add(-time.Minute)
		piStore(t, path, codexJWT(t, codexTestAccount, expires), expires)
		var listenConfig net.ListenConfig
		listener, err := listenConfig.Listen(t.Context(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		address := listener.Addr().String()
		if err = listener.Close(); err != nil {
			t.Fatal(err)
		}
		previousClient, previousURL := client, codexTokenEndpoint
		client = &http.Client{Timeout: 2 * time.Second}
		codexTokenEndpoint = "http://" + address + "/oauth"
		t.Cleanup(func() { client, codexTokenEndpoint = previousClient, previousURL })
		source, err := NewCodexSource(path, piSelection)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = source.Access(t.Context()); !errors.Is(err, ErrCodexUnavailable) {
			t.Fatalf("error = %v, want ErrCodexUnavailable", err)
		}
	})
}

func TestCodexLoginEnvelopeValidation(t *testing.T) {
	base := func(t *testing.T) map[string]any {
		return map[string]any{
			"OPENAI_API_KEY": nil,
			tokensField: map[string]any{
				accessTokenField:  codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)),
				refreshTokenField: codexTestRefresh,
				"account_id":      codexTestAccount,
			},
		}
	}
	cases := []struct {
		name    string
		mutate  func(map[string]any)
		wantErr bool
	}{
		{"legacy envelope", func(map[string]any) {}, false},
		{"legacy with api key", func(document map[string]any) { document["OPENAI_API_KEY"] = "sk-test" }, true},
		{"public issuer", func(document map[string]any) {
			document[tokensField].(map[string]any)["oauth_provenance"] = map[string]string{issuerField: issuer}
		}, false},
		{"public issuer trailing slash", func(document map[string]any) {
			document[tokensField].(map[string]any)["oauth_provenance"] = map[string]string{issuerField: issuer + "/"}
		}, false},
		{"foreign issuer", func(document map[string]any) {
			document[tokensField].(map[string]any)["oauth_provenance"] = map[string]string{issuerField: "https://auth.example.test"}
		}, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth.json")
			document := base(t)
			tc.mutate(document)
			writeDocument(t, path, document)
			source, err := NewCodexSource(path, "")
			if tc.wantErr {
				if err == nil {
					t.Fatal("unsupported login accepted")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if _, err = source.Access(t.Context()); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCodexUnwritableDirectory(t *testing.T) {
	for _, tc := range []struct {
		name    string
		expires time.Duration
		wantErr bool
	}{
		{"valid token is served", time.Minute, false},
		{"expired token fails", -time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			directory := t.TempDir()
			path := filepath.Join(directory, "auth.json")
			expires := time.Now().Add(tc.expires)
			piStore(t, path, codexJWT(t, codexTestAccount, expires), expires)
			if err := os.Chmod(directory, 0o500); err != nil { // #nosec G302 -- a directory needs owner read and execute.
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(directory, 0o700) }) // #nosec G302 -- restore a directory.
			fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
				t.Fatal("an unwritable store must not be refreshed")
				return nil, errors.New("unexpected refresh")
			})
			source, err := NewCodexSource(path, piSelection)
			if err != nil {
				t.Fatal(err)
			}
			_, err = source.Access(t.Context())
			if tc.wantErr {
				if !errors.Is(err, ErrCodexUnavailable) {
					t.Fatalf("error = %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCodexPersistRejectsNullDocument(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Hour)), time.Now().Add(time.Hour))
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err = json.Unmarshal(readFile(t, path), &document); err != nil {
		t.Fatal(err)
	}
	document[selection] = json.RawMessage("null")
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, encoded, 0o600); err != nil {
		t.Fatal(err)
	}
	credential := codexCredential{
		access: accessField, refresh: refreshField, account: codexTestAccount,
		expires: time.Now().Add(time.Hour), format: piAuthFormat,
	}
	if err = source.persist(credential, ""); !errors.Is(err, ErrCodexCredentials) {
		t.Fatalf("error = %v, want ErrCodexCredentials", err)
	}
}

func TestCodexRefreshWaitsForOwnerCommit(t *testing.T) {
	previousWait := codexRotationWait
	codexRotationWait = time.Second
	t.Cleanup(func() { codexRotationWait = previousWait })
	path := filepath.Join(t.TempDir(), "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	peerAccess := codexJWT(t, codexTestAccount, time.Now().Add(time.Hour))
	peerDocument, err := json.Marshal(map[string]any{
		piSelection: map[string]any{
			typeField: oauthType, accessField: peerAccess, refreshField: "refresh-peer",
			expiresField: time.Now().Add(time.Hour).UnixMilli(), accountField: codexTestAccount,
		},
		otherEntry: map[string]any{typeField: apiKeyType, "key": keepKey},
	})
	if err != nil {
		t.Fatal(err)
	}
	written := make(chan error, 1)
	fakeCodexTokenService(t, func(*http.Request) (*http.Response, error) {
		go func() {
			release, lockErr := lockPiCredential(context.Background(), path, 3*time.Second)
			if lockErr != nil {
				written <- lockErr
				return
			}
			defer release()
			written <- os.WriteFile(path, peerDocument, 0o600)
		}()
		return &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{contentTypeHeader: {jsonMediaType}},
			Body:       io.NopCloser(strings.NewReader(`{"error":"invalid_grant"}`)),
		}, nil
	})
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	grant, err := source.Access(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if writeErr := <-written; writeErr != nil {
		t.Fatal(writeErr)
	}
	if grant.Token != peerAccess {
		t.Fatal("the owner's committed grant was not adopted")
	}
}

func TestCodexRefreshDoesNotReplayLostToken(t *testing.T) {
	shortRotationWait(t)
	path := filepath.Join(t.TempDir(), "auth.json")
	access := codexJWT(t, codexTestAccount, time.Now().Add(time.Minute))
	piStore(t, path, access, time.Now().Add(time.Minute))
	var calls atomic.Int32
	previousClient, previousURL := client, codexTokenEndpoint
	client = &http.Client{Timeout: 3 * time.Second}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	}))
	codexTokenEndpoint = server.URL
	t.Cleanup(func() {
		server.Close()
		client, codexTokenEndpoint = previousClient, previousURL
	})
	source, err := NewCodexSource(path, piSelection)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		grant, accessErr := source.Access(t.Context())
		if accessErr != nil {
			t.Fatal(accessErr)
		}
		if grant.Token != access {
			t.Fatal("the still-valid token was not served")
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d, want one within the spent-token cooldown", calls.Load())
	}
}

func TestCodexPersistRetriesAfterStoreRecovers(t *testing.T) {
	previous := codexPersistRetry
	codexPersistRetry = time.Millisecond
	t.Cleanup(func() { codexPersistRetry = previous })
	directory := t.TempDir()
	path := filepath.Join(directory, "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	var calls atomic.Int32
	respond := tokenResponseBody(t, codexTestAccount, time.Hour) //nolint:bodyclose // The code under test closes the response.
	fakeCodexTokenService(t, func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		if err := os.Chmod(directory, 0o500); err != nil { // #nosec G302 -- a directory needs owner read and execute.
			return nil, err
		}
		return respond(request)
	})
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) }) // #nosec G302 -- restore a directory.
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	first, err := source.Access(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(directory, 0o700); err != nil { // #nosec G302 -- restore a directory.
		t.Fatal(err)
	}
	// The failed write also left the owner's lock directory behind.
	if err = os.RemoveAll(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * codexPersistRetry)
	second, err := source.Access(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if second.Token != first.Token {
		t.Fatalf("token = %q, want the rotated grant", second.Token)
	}
	var entry struct {
		Refresh string `json:"refresh"`
	}
	if err = json.Unmarshal(readDocument(t, path)[selection], &entry); err != nil {
		t.Fatal(err)
	}
	if entry.Refresh != codexTestRefreshNew {
		t.Fatalf("persisted refresh = %q", entry.Refresh)
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d", calls.Load())
	}
}

func TestCodexPersistKeepsReadOnlyFile(t *testing.T) {
	previous := codexPersistRetry
	codexPersistRetry = time.Millisecond
	t.Cleanup(func() { codexPersistRetry = previous })
	directory := t.TempDir()
	path := filepath.Join(directory, "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	respond := tokenResponseBody(t, codexTestAccount, time.Hour) //nolint:bodyclose // The code under test closes the response.
	fakeCodexTokenService(t, func(request *http.Request) (*http.Response, error) {
		if err := os.Chmod(directory, 0o500); err != nil { // #nosec G302 -- a directory needs owner read and execute.
			return nil, err
		}
		return respond(request)
	})
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) }) // #nosec G302 -- restore a directory.
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = source.Access(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(directory, 0o700); err != nil { // #nosec G302 -- restore a directory.
		t.Fatal(err)
	}
	if err = os.Chmod(path, 0o400); err != nil {
		t.Fatal(err)
	}
	before := readFile(t, path)
	if err = os.RemoveAll(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * codexPersistRetry)
	if _, err = source.Access(t.Context()); err != nil {
		t.Fatal(err)
	}
	if string(readFile(t, path)) != string(before) {
		t.Fatal("repair rewrote a read-only credential")
	}
	if info, statErr := os.Stat(path); statErr != nil || info.Mode().Perm() != 0o400 {
		t.Fatal("repair changed the credential mode")
	}
}

func TestCodexPersistRepairsAfterOwnerSwitch(t *testing.T) {
	previous := codexPersistRetry
	codexPersistRetry = time.Millisecond
	t.Cleanup(func() { codexPersistRetry = previous })
	directory := t.TempDir()
	path := filepath.Join(directory, "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	respond := tokenResponseBody(t, codexTestAccount, time.Hour) //nolint:bodyclose // The code under test closes the response.
	fakeCodexTokenService(t, func(request *http.Request) (*http.Response, error) {
		if err := os.Chmod(directory, 0o500); err != nil { // #nosec G302 -- a directory needs owner read and execute.
			return nil, err
		}
		return respond(request)
	})
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) }) // #nosec G302 -- restore a directory.
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = source.Access(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = os.Chmod(directory, 0o700); err != nil { // #nosec G302 -- restore a directory.
		t.Fatal(err)
	}
	ownerAccess := codexJWT(t, codexTestAccount, time.Now().Add(time.Hour))
	writeDocument(t, path, map[string]any{
		piSelection: map[string]any{
			typeField: oauthType, accessField: ownerAccess, refreshField: "owner-refresh",
			expiresField: time.Now().Add(time.Hour).UnixMilli(), accountField: codexTestAccount,
		},
	})
	grant, err := source.Access(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if grant.Token != ownerAccess {
		t.Fatal("the owner's new login was not adopted")
	}
}

func TestCodexPersistRepairsAfterFallbackExpiry(t *testing.T) {
	previous := codexPersistRetry
	codexPersistRetry = time.Millisecond
	t.Cleanup(func() { codexPersistRetry = previous })
	directory := t.TempDir()
	path := filepath.Join(directory, "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	var calls atomic.Int32
	first := true
	respond := tokenResponseBody(t, codexTestAccount, time.Second) //nolint:bodyclose // The code under test closes the response.
	fakeCodexTokenService(t, func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		if first {
			first = false
			if err := os.Chmod(directory, 0o500); err != nil { // #nosec G302 -- a directory needs owner read and execute.
				return nil, err
			}
		} else if got := request.FormValue(refreshTokenField); got != codexTestRefreshNew {
			t.Errorf("second exchange refresh = %q, want the repaired grant", got)
		}
		return respond(request)
	})
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) }) // #nosec G302 -- restore a directory.
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = source.Access(t.Context()); err != nil {
		t.Fatal(err)
	}
	source.persistAfter = time.Now().Add(time.Hour)
	if err = os.Chmod(directory, 0o700); err != nil { // #nosec G302 -- restore a directory.
		t.Fatal(err)
	}
	if err = os.RemoveAll(path + ".lock"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err = source.Access(t.Context()); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 2 {
		t.Fatalf("refresh calls = %d, want the repair exchange", calls.Load())
	}
}

func TestCodexPersistFailureKeepsRotatedGrant(t *testing.T) {
	directory := t.TempDir()
	path := filepath.Join(directory, "auth.json")
	selection := piSelection
	piStore(t, path, codexJWT(t, codexTestAccount, time.Now().Add(time.Minute)), time.Now().Add(time.Minute))
	var calls atomic.Int32
	respond := tokenResponseBody(t, codexTestAccount, time.Hour) //nolint:bodyclose // The code under test closes the response.
	fakeCodexTokenService(t, func(request *http.Request) (*http.Response, error) {
		calls.Add(1)
		if err := os.Chmod(directory, 0o500); err != nil { // #nosec G302 -- a directory needs owner read and execute.
			return nil, err
		}
		return respond(request)
	})
	t.Cleanup(func() { _ = os.Chmod(directory, 0o700) }) // #nosec G302 -- restore a directory.
	source, err := NewCodexSource(path, selection)
	if err != nil {
		t.Fatal(err)
	}
	var events bytes.Buffer
	source.SetLogger("plan", slog.New(slog.NewTextHandler(&events, nil)))
	first, err := source.Access(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if first.Token == "" {
		t.Fatal("missing rotated access token")
	}
	second, err := source.Access(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if second.Token != first.Token {
		t.Fatal("the in-memory rotated grant was not served")
	}
	if calls.Load() != 1 {
		t.Fatalf("refresh calls = %d", calls.Load())
	}
	for _, event := range []string{eventRefreshStarted, eventRefreshSucceeded, eventPersistFailed, eventFallback} {
		if count := strings.Count(events.String(), `msg="`+event+`" upstream=plan`); count != 1 {
			t.Errorf("%q logged %d times:\n%s", event, count, events.String())
		}
	}
	for _, secret := range []string{first.Token, codexTestRefresh, codexTestRefreshNew, codexTestAccount, path} {
		if strings.Contains(events.String(), secret) {
			t.Fatalf("audit events leak %q", secret)
		}
	}
}

// Two contenders see one stale lock. The first is held before it breaks the
// lock while the second takes over; the first must leave the new lock alone.
func TestPiStaleLockRecoveryAdmitsOneOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	lockPath := path + ".lock"
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	seen, resume := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	previous := piStaleLockOpened
	piStaleLockOpened = func() {
		if first.CompareAndSwap(false, true) {
			close(seen)
			<-resume
		}
	}
	t.Cleanup(func() { piStaleLockOpened = previous })
	late := make(chan error, 1)
	go func() {
		release, err := lockPiCredential(context.Background(), path, 100*time.Millisecond)
		if err == nil {
			release()
		}
		late <- err
	}()
	<-seen
	release, err := lockPiCredential(t.Context(), path, time.Second)
	if err != nil {
		close(resume)
		t.Fatal(err)
	}
	defer release()
	owned, err := os.Stat(lockPath)
	close(resume)
	if err != nil {
		t.Fatal(err)
	}
	if err = <-late; !errors.Is(err, ErrCodexUnavailable) {
		t.Fatalf("late contender error = %v, want ErrCodexUnavailable", err)
	}
	if info, statErr := os.Stat(lockPath); statErr != nil || !sameFile(info, owned) {
		t.Fatal("late contender removed the new owner's lock")
	}
}

func TestPiStaleLockRemovalFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "auth.json")
	lockPath := path + ".lock"
	if err := os.Mkdir(lockPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lockPath, "held"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Minute)
	if err := os.Chtimes(lockPath, old, old); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := lockPiCredential(t.Context(), path, 100*time.Millisecond); !errors.Is(err, ErrCodexUnavailable) {
		t.Fatalf("error = %v, want ErrCodexUnavailable", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("stale lock wait took %v", elapsed)
	}
}

func TestPiLockReleaseKeepsReplacement(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stamp time.Time
	}{
		{"newer mtime", time.Now().Add(time.Minute)},
		{"older mtime", time.Now().Add(-time.Minute)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "auth.json")
			lockPath := path + ".lock"
			release, err := lockPiCredential(t.Context(), path, time.Second)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.RemoveAll(lockPath); err != nil {
				t.Fatal(err)
			}
			if err = os.Mkdir(lockPath, 0o700); err != nil {
				t.Fatal(err)
			}
			if err = os.Chtimes(lockPath, tc.stamp, tc.stamp); err != nil {
				t.Fatal(err)
			}
			release()
			if _, statErr := os.Stat(lockPath); statErr != nil {
				t.Fatal("replacement lock was removed")
			}
		})
	}
}
