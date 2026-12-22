package relay

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alexei-led/claude-proxy/internal/chatgpt"
)

const (
	codexTestAccount  = "codex-account"
	testTLSServerName = "example.com"
	codexTestEndpoint = "https://codex.test/backend-api/codex/responses"
)

func codexToken(t *testing.T, expires time.Time) string {
	t.Helper()
	claims, err := json.Marshal(map[string]any{
		"exp":                         expires.Unix(),
		"https://api.openai.com/auth": map[string]string{"chatgpt_account_id": codexTestAccount},
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none"}`)) + "." +
		base64.RawURLEncoding.EncodeToString(claims) + ".signature"
}

func codexCLIStore(t *testing.T, access string) string {
	t.Helper()
	body, err := json.Marshal(map[string]any{
		"auth_mode": "chatgpt",
		"tokens": map[string]any{
			"access_token": access, "refresh_token": "refresh",
			"account_id": codexTestAccount,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func codexConfig(t *testing.T, auth string, extraModels ...string) string {
	t.Helper()
	return codexConfigAt(t, codexEndpoint, auth, extraModels...)
}

func codexConfigAt(t *testing.T, endpoint, auth string, extraModels ...string) string {
	t.Helper()
	return configFixture(t, func(s string) string {
		models := append([]string{`"gpt":{"upstream":"codex","upstream_model":"exact-model"}`}, extraModels...)
		return strings.NewReplacer(
			`"upstreams":{`, `"upstreams":{"codex":{"messages_url":"`+endpoint+`","auth":`+auth+`},`,
			`"models":{`, `"models":{`+strings.Join(models, ",")+`,`,
		).Replace(s)
	})
}

func TestCodexConfig(t *testing.T) {
	file := writeFixture(t, "auth.json", codexCLIStore(t, codexToken(t, time.Now().Add(time.Hour))), 0o600)
	home := t.TempDir()
	if err := os.WriteFile(filepath.Join(home, "auth.json"), []byte(codexCLIStore(t, codexToken(t, time.Now().Add(time.Hour)))), 0o600); err != nil {
		t.Fatal(err)
	}
	piFile := writeFixture(t, "pi.json", `{"openai-codex-work":{"type":"oauth","access":"`+codexToken(t, time.Now().Add(time.Hour))+`","refresh":"refresh","expires":`+strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)+`,"accountId":"`+codexTestAccount+`"}}`, 0o600)
	valid := []struct {
		name string
		auth string
	}{
		{"credential file", `{"mode":"codex_oauth","credential_file":"` + file + `"}`},
		{"codex home", `{"mode":"codex_oauth","codex_home":"` + home + `"}`},
		{"pi credential", `{"mode":"codex_oauth","credential_file":"` + piFile + `","credential":"openai-codex-work"}`},
	}
	for _, tc := range valid {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadConfig(codexConfig(t, tc.auth)); err != nil {
				t.Fatal(err)
			}
		})
	}
	invalid := []struct {
		name string
		auth string
	}{
		{"wrong endpoint", `{"mode":"codex_oauth","credential_file":"` + file + `"}`},
		{"no source", `{"mode":"codex_oauth"}`},
		{"two sources", `{"mode":"codex_oauth","credential_file":"` + file + `","codex_home":"` + home + `"}`},
		{"selection with home", `{"mode":"codex_oauth","codex_home":"` + home + `","credential":"openai-codex-work"}`},
		{"key file", `{"mode":"codex_oauth","credential_file":"` + file + `","key_file":"` + file + `"}`},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			endpoint := codexEndpoint
			if tc.name == "wrong endpoint" {
				endpoint = planEndpoint
			}
			if _, err := LoadConfig(codexConfigAt(t, endpoint, tc.auth)); err == nil {
				t.Fatal("invalid codex route accepted")
			}
		})
	}
	const codexUpstream = "codex"
	for _, tc := range []struct{ name, upstream, tier string }{
		{"unknown tier", codexUpstream, `"flex"`},
		{"Fast label is not the wire value", codexUpstream, `"fast"`},
		{"empty tier", codexUpstream, `""`},
		{"null tier", codexUpstream, "null"},
		{"non-string tier", codexUpstream, "1"},
		{"native route with tier", "native", `"priority"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			modelEntry := `"with-tier":{"upstream":"` + tc.upstream + `","service_tier":` + tc.tier + `}`
			path := codexConfig(t, valid[0].auth, modelEntry)
			if _, err := LoadConfig(path); err == nil {
				t.Error("server accepted an invalid service tier")
			}
			if _, err := LoadClientConfig(path); err == nil {
				t.Error("client accepted an invalid service tier")
			}
		})
	}
	t.Run("native route rejects codex fields", func(t *testing.T) {
		path := configFixture(t, func(s string) string {
			return strings.Replace(s, oauthFragment, `"mode":"none","credential_file":"`+file+`"`, 1)
		})
		if _, err := LoadConfig(path); err == nil {
			t.Fatal("codex credential accepted on a native route")
		}
	})
}

func TestCodexHTTPErrors(t *testing.T) {
	previous := codexEndpoint
	codexEndpoint = codexTestEndpoint
	t.Cleanup(func() { codexEndpoint = previous })
	for _, tc := range []struct {
		name, body, message, code string
		upstream, status          int
	}{
		{"rejected credential", `{"error":{"message":"private detail","type":"invalid_request_error","code":"token_expired"}}`, codexSignInMessage, "token_expired", 401, 401},
		{"context overflow", `{"error":{"message":"private detail","code":"context_length_exceeded"}}`, promptTooLongMessage, "context_length_exceeded", 413, 400},
		{"unreadable body", `<html>private detail</html>`, planFailedMessage, "", 403, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			file := writeFixture(t, "auth.json", codexCLIStore(t, codexToken(t, time.Now().Add(time.Hour))), 0o600)
			config, err := LoadConfig(codexConfig(t, `{"mode":"codex_oauth","credential_file":"`+file+`"}`))
			if err != nil {
				t.Fatal(err)
			}
			server := newTestRelay(t, config)
			var logs bytes.Buffer
			server.logger = slog.New(slog.NewJSONHandler(&logs, nil))
			fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.upstream)
				_, _ = io.WriteString(w, tc.body)
			}))
			t.Cleanup(fake.Close)
			pool := x509.NewCertPool()
			pool.AddCert(fake.Certificate())
			server.transport.TLSClientConfig.RootCAs = pool
			server.transport.TLSClientConfig.ServerName = testTLSServerName
			server.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
				var dialer net.Dialer
				return dialer.DialContext(ctx, network, fake.Listener.Addr().String())
			}
			t.Cleanup(server.transport.CloseIdleConnections)
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, request(http.MethodPost, messagesPath, strings.Replace(planBody, testModel, "gpt", 1)))
			body := recorder.Body.String()
			if recorder.Code != tc.status || !strings.Contains(body, tc.message) || strings.Contains(body, "private detail") {
				t.Fatalf("status=%d body=%s", recorder.Code, body)
			}
			records := jsonRecords(t, &logs, "request")
			if len(records) != 1 || strings.Contains(logs.String(), "private detail") {
				t.Fatalf("records=%v", records)
			}
			if code, _ := records[0]["failure_code"].(string); code != tc.code {
				t.Fatalf("failure_code=%q, want %q", code, tc.code)
			}
		})
	}
}

func TestCodexRoute(t *testing.T) {
	previous := codexEndpoint
	codexEndpoint = codexTestEndpoint
	t.Cleanup(func() { codexEndpoint = previous })
	access := codexToken(t, time.Now().Add(time.Hour))
	file := writeFixture(t, "auth.json", codexCLIStore(t, access), 0o600)
	config, err := LoadConfig(codexConfig(t, `{"mode":"codex_oauth","credential_file":"`+file+`"}`,
		`"gpt-fast":{"upstream":"codex","upstream_model":"exact-model","service_tier":"priority"}`))
	if err != nil {
		t.Fatal(err)
	}
	server := newTestRelay(t, config)
	type capturedRequest struct {
		key  string
		tier json.RawMessage
	}
	captured := make(chan capturedRequest, 1)
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/backend-api/codex/responses" {
			t.Errorf("path = %s", r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer "+access || r.Header.Get("Chatgpt-Account-Id") != codexTestAccount || r.Header.Get("Originator") != "claude-proxy" {
			t.Errorf("unexpected headers: %v", r.Header)
		}
		body, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			t.Error(readErr)
		}
		var payload struct {
			CacheKey json.RawMessage `json:"prompt_cache_key"`
			Tier     json.RawMessage `json:"service_tier"`
		}
		if err := json.Unmarshal(body, &payload); err != nil {
			t.Error(err)
		}
		key := ""
		sessions := r.Header.Values("Session-Id")
		if payload.CacheKey == nil {
			if len(sessions) != 0 {
				t.Error("session header must be omitted when the cache key is absent")
			}
		} else if json.Unmarshal(payload.CacheKey, &key) != nil || key == "" || len(sessions) != 1 || sessions[0] != key {
			t.Error("expected the same non-empty key in the body and session header")
		}
		if strings.Contains(string(body), `"metadata":`) || strings.Contains(string(body), "untrusted-key") {
			t.Error("client metadata or caller-supplied key leaked to Codex")
		}
		captured <- capturedRequest{key: key, tier: payload.Tier}
		for _, want := range []string{`"store":false`, `"stream":true`, `"model":"exact-model"`} {
			if !strings.Contains(string(body), want) {
				t.Errorf("missing %s in %s", want, body)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: "+`{"type":"response.created","response":{"id":"resp_test","model":"exact-model"}}`+"\n\n")
		_, _ = io.WriteString(w, "data: "+`{"type":"response.completed","response":{"id":"resp_test","model":"exact-model","usage":{"input_tokens":1000,"output_tokens":10,"input_tokens_details":{"cached_tokens":800}},"output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`+"\n\n")
	}))
	t.Cleanup(fake.Close)
	pool := x509.NewCertPool()
	pool.AddCert(fake.Certificate())
	server.transport.TLSClientConfig.RootCAs = pool
	server.transport.TLSClientConfig.ServerName = testTLSServerName
	server.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dialer net.Dialer
		return dialer.DialContext(ctx, network, fake.Listener.Addr().String())
	}
	t.Cleanup(server.transport.CloseIdleConnections)

	const metadata = `"metadata":{"user_id":"{\"session_id\":\"synthetic-session\"}"},`
	body := strings.Replace(planBody, "{", `{"stream":true,"prompt_cache_key":"untrusted-key","service_tier":"priority",`+metadata, 1)
	body = strings.Replace(body, testModel, "gpt", 1)
	send := func(t *testing.T, body, modelID, tierJSON string) string {
		t.Helper()
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request(http.MethodPost, messagesPath, body))
		var observed capturedRequest
		select {
		case observed = <-captured:
		default:
			t.Fatalf("request did not reach Codex: status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		if recorder.Code != http.StatusOK || !strings.Contains(recorder.Body.String(), "message_stop") || !strings.Contains(recorder.Body.String(), `"model":"`+modelID+`"`) || !strings.Contains(recorder.Body.String(), `"cache_read_input_tokens":800`) {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		assertCodexServiceTier(t, observed.tier, tierJSON)
		return observed.key
	}
	keyFor := func(t *testing.T, body string) string {
		t.Helper()
		return send(t, body, "gpt", "")
	}
	t.Run("Fast alias", func(t *testing.T) {
		fast := strings.NewReplacer(`"model":"gpt"`, `"model":"gpt-fast"`, `"service_tier":"priority"`, `"service_tier":"flex"`).Replace(body)
		_ = send(t, fast, "gpt-fast", `"priority"`)
	})
	first := keyFor(t, body)
	assertLatestModel(t, server, "synthetic-session", "gpt")
	followUp := strings.TrimSuffix(body, `]}`) + `,{"role":"user","content":"follow-up"}]}`
	followUp = strings.Replace(followUp, `\"session_id\"`, `\"agent_id\":\"different-agent\",\"session_id\"`, 1)
	if second := keyFor(t, followUp); first == "" || second != first || strings.Contains(first, "synthetic-session") {
		t.Fatal("successive requests did not share a non-empty opaque key")
	}
	if other := keyFor(t, strings.Replace(body, "synthetic-session", "another-session", 1)); other == "" || other == first {
		t.Fatal("a different session did not receive a distinct key")
	}
	for _, tc := range []struct{ name, metadata string }{
		{"missing metadata", ""},
		{"opaque user ID", `"metadata":{"user_id":"synthetic-person"},`},
		{"malformed identity", `"metadata":{"user_id":"{\"session_id\":\"synthetic-session\""},`},
		{"non-string session", `"metadata":{"user_id":"{\"session_id\":123}"},`},
		{"duplicate metadata", metadata + strings.Replace(metadata, "synthetic-session", "second-session", 1)},
		{"mis-cased metadata", strings.Replace(metadata, `"metadata"`, `"Metadata"`, 1)},
		{"duplicate user ID", `"metadata":{"user_id":"{\"session_id\":\"first\"}","user_id":"{\"session_id\":\"second\"}"},`},
		{"mis-cased user ID", strings.Replace(metadata, `"user_id"`, `"User_ID"`, 1)},
		{"duplicate session", `"metadata":{"user_id":"{\"session_id\":\"first\",\"session_id\":\"second\"}"},`},
		{"mis-cased session override", `"metadata":{"user_id":"{\"session_id\":\"first\",\"SESSION_ID\":\"second\"}"},`},
		{"unpaired surrogate in user ID", strings.Replace(metadata, "synthetic-session", `\ud800`, 1)},
		{"unpaired surrogate in session ID", strings.Replace(metadata, "synthetic-session", `\\ud801`, 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if key := keyFor(t, strings.Replace(body, metadata, tc.metadata, 1)); key != "" {
				t.Fatal("unstable metadata produced a cache key")
			}
		})
	}
}

func assertCodexServiceTier(t *testing.T, actual json.RawMessage, want string) {
	t.Helper()
	if string(actual) != want {
		t.Fatalf("upstream service tier = %s, want %s", actual, want)
	}
}

func TestCodexCacheNamespace(t *testing.T) {
	cfg := testConfig(t)
	initial := newTestRelay(t, cfg)
	next := newTestRelay(t, cfg)
	metadata := json.RawMessage(`{"user_id":"{\"session_id\":\"fixed-session\"}"}`)
	grant := &chatgpt.CodexGrant{HistoryScope: "first-credential"}
	first := initial.codexCacheKey(metadata, grant)
	if first == "" || next.codexCacheKey(metadata, grant) == first {
		t.Fatal("fresh relays must use distinct cache namespaces")
	}
	if initial.codexCacheKey(metadata, &chatgpt.CodexGrant{HistoryScope: "second-credential"}) == first {
		t.Fatal("different credentials must use distinct cache namespaces")
	}
	reload := NewReloadableServer(t.Context(), initial)
	defer reload.Close()
	if !reload.ReplaceIfIdle(t.Context(), next) || next.codexCacheKey(metadata, grant) != first {
		t.Fatal("compatible reload did not retain the cache namespace")
	}
}

func TestCodexRouteRequiresCredential(t *testing.T) {
	previous := codexEndpoint
	codexEndpoint = codexTestEndpoint
	t.Cleanup(func() { codexEndpoint = previous })
	file := writeFixture(t, "auth.json", codexCLIStore(t, codexToken(t, time.Now().Add(time.Hour))), 0o600)
	config, err := LoadConfig(codexConfig(t, `{"mode":"codex_oauth","credential_file":"`+file+`"}`))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	recorder := httptest.NewRecorder()
	newTestRelay(t, config).ServeHTTP(recorder, request(http.MethodPost, messagesPath, strings.Replace(planBody, testModel, "gpt", 1)))
	if recorder.Code != http.StatusUnauthorized || !strings.Contains(recorder.Body.String(), "run pi or codex") {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
}
