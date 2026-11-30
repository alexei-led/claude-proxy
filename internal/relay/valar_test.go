package relay

import (
	"context"
	"crypto/x509"

	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestValarDirectSSO(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "config.json")
	save := func(content string) {
		t.Helper()
		tmp := filepath.Join(dir, "current")
		if err := os.WriteFile(tmp, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, file); err != nil {
			t.Fatal(err)
		}
	}
	const first = "vlrsso_fixture_one"
	const second = "vlrsso_fixture_two"
	path := configFixture(t, func(s string) string {
		return strings.NewReplacer("http://127.0.0.1:12345/native/messages", valarOrigin+messagesPath, oauthFragment, `"mode":"valar_sso","key_file":"`+file+`"`).Replace(s)
	})
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestRelay(t, cfg)
	tokens := make(chan string, 8)
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens <- r.Header.Get("Authorization")
		if r.Host != "api.valarhq.ai" || r.URL.Path != messagesPath || r.Header.Get("X-Valar-Harness") != "claude" || r.Header.Get("X-Valar-Client-Id") != "fixture" {
			t.Error("wrong destination or attribution")
		}
		for _, k := range []string{localKeyHeader, "X-Api-Key", "Cookie", "X-Valar-Cli-Version", "X-Dci-Gw-Upstream", "X-Dci-Gw-Version", "X-Valar-Completion-Window"} {
			if r.Header.Get(k) != "" {
				t.Errorf("forwarded client header %s", k)
			}
		}
		_, _ = io.WriteString(w, `{"content":[]}`)
	}))
	defer fake.Close()
	pool := x509.NewCertPool()
	pool.AddCert(fake.Certificate())
	srv.transport.TLSClientConfig.RootCAs = pool
	srv.transport.TLSClientConfig.ServerName = testTLSServerName
	srv.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var dial net.Dialer
		return dial.DialContext(ctx, network, fake.Listener.Addr().String())
	}
	defer srv.transport.CloseIdleConnections()
	invoke := func(t *testing.T, want int) {
		t.Helper()
		r := request(http.MethodPost, messagesPath, planBody)
		r.Header.Set("X-Api-Key", "unrelated-client-key")
		r.Header.Set("X-Valar-Client-Id", "spoofed")
		r.Header.Set("X-Valar-Cli-Version", "client-value")
		r.Header.Set("X-Dci-Gw-Upstream", "spoofed")
		r.Header.Set("X-Dci-Gw-Version", "spoofed")
		r.Header.Set("X-Valar-Completion-Window", "spoofed")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != want || strings.Contains(w.Body.String(), "vlrsso_") {
			t.Errorf("unexpected response status %d", w.Code)
		}
	}
	invoke(t, http.StatusUnauthorized)
	for _, k := range []string{first, second} {
		save(`{"api_key":"` + k + `","endpoint":"https://api.valarhq.ai","user_id":"fixture"}`)
		t.Run("concurrent agents", func(t *testing.T) {
			for range 3 {
				t.Run("request", func(t *testing.T) { t.Parallel(); invoke(t, http.StatusOK) })
			}
		})
		for range 3 {
			select {
			case got := <-tokens:
				if got != "Bearer "+k {
					t.Fatal("wrong Valar session selected")
				}
			default:
				t.Fatal("request missing")
			}
		}
	}
	for _, s := range []string{`{}`, `{"api_key":"vlrcode_fixture"}`, `{"api_key":"vlrsso_test","sso_ended_at":"2026-11-01T12:00:00Z"}`, `{"api_key":"vlrsso_test","endpoint":"https://other.invalid"}`, `{"api_key":"vlrsso_bad\nvalue"}`} {
		save(s)
		invoke(t, http.StatusUnauthorized)
	}
	select {
	case <-tokens:
		t.Fatal("forwarded without a valid login")
	default:
	}
}
func TestValarDestination(t *testing.T) {
	for _, urls := range [][2]string{{valarOrigin + "/wrong", ""}, {valarOrigin + messagesPath, "https://another.invalid/v1/messages/count_tokens"}} {
		_, err := valarConfigPath("profile.json", upstreamConfig{MessagesURL: urls[0], CountTokensURL: urls[1]})
		if err == nil {
			t.Fatal("accepted non-Valar destination")
		}
	}
}

func TestValarGateway(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "session.json")
	save := func(token, ended string) {
		t.Helper()
		if err := os.WriteFile(file, []byte(`{"api_key":"`+token+`","sso_ended_at":"`+ended+`","user_id":"fixture"}`), 0600); err != nil {
			t.Fatal(err)
		}
	}
	tokens := make(chan string, 3)
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tokens <- r.Header.Get("Authorization")
		if r.URL.Path != "/gateway/v1/messages" || r.URL.RawQuery != "" {
			t.Error("wrong gateway URL")
		}
		for key, want := range map[string]string{"X-Dci-Gw-Upstream": "valar", "X-Valar-Completion-Window": "asap", "X-Dci-Gw-Version": "v2"} {
			if r.Header.Get(key) != want {
				t.Errorf("wrong %s", key)
			}
		}
		if r.Header.Get("X-Api-Key") != "" || r.Header.Get(localKeyHeader) != "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer vlrsso_fixture_") {
			t.Error("wrong authorization")
		}
		if r.Header.Get("X-Test-Redirect") != "" || r.Header.Get("X-Valar-Client-Id") != "" {
			t.Error("unexpected client or attribution header")
		}
		if r.Header.Get("Authorization") == "Bearer vlrsso_fixture_redirect" {
			http.Redirect(w, r, "https://redirect.invalid/secret", http.StatusFound)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	}))
	defer fake.Close()
	base := fake.URL + "/gateway"
	path := configFixture(t, func(s string) string {
		return strings.NewReplacer("http://127.0.0.1:12345/native/messages", base+messagesPath, oauthFragment, `"mode":"valar_sso","key_file":"`+file+`","gateway_base_url":"`+base+`"`).Replace(s)
	})
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestRelay(t, cfg)
	pool := x509.NewCertPool()
	pool.AddCert(fake.Certificate())
	srv.transport.TLSClientConfig.RootCAs = pool
	defer srv.transport.CloseIdleConnections()
	invoke := func(path string, want int) {
		t.Helper()
		r := request(http.MethodPost, path, planBody)
		r.Header.Set("X-Api-Key", "client-key")
		r.Header.Set("X-Dci-Gw-Upstream", "spoofed")
		r.Header.Set("X-Dci-Gw-Version", "spoofed")
		r.Header.Set("X-Valar-Completion-Window", "spoofed")
		r.Header.Set("X-Test-Redirect", "spoofed")
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != want || w.Header().Get("Location") != "" || strings.Contains(w.Body.String(), "redirect.invalid") {
			t.Errorf("unexpected response %d", w.Code)
		}
	}
	save("vlrsso_fixture_one", "")
	invoke(messagesPath+"?other=value", http.StatusOK)
	save("vlrsso_fixture_two", "")
	invoke(messagesPath, http.StatusOK)
	save("vlrsso_fixture_redirect", "")
	invoke(messagesPath, http.StatusBadGateway)
	for _, want := range []string{"Bearer vlrsso_fixture_one", "Bearer vlrsso_fixture_two", "Bearer vlrsso_fixture_redirect"} {
		select {
		case got := <-tokens:
			if got != want {
				t.Error("wrong Valar session selected")
			}
		default:
			t.Error("gateway request missing")
		}
	}
	invoke(countTokensPath, http.StatusNotFound)
	save("vlrsso_fixture_ended", "2026-01-01")
	invoke(messagesPath, http.StatusUnauthorized)
}

func TestValarGatewayPrivateConfig(t *testing.T) {
	path := configFixture(t, func(s string) string {
		return strings.NewReplacer("http://127.0.0.1:12345/native/messages", "https://gateway.invalid/v1/messages", oauthFragment, `"mode":"valar_sso","gateway_base_url":"https://gateway.invalid"`).Replace(s)
	})
	// #nosec G302 -- The test checks that public read access is rejected.
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("accepted non-private gateway configuration")
	}
}

func TestValarGatewayUnsafeConfig(t *testing.T) {
	const gateway = "https://gateway.invalid"
	const gatewayMessages = gateway + messagesPath
	for _, tc := range []struct{ base, messages, count, mode string }{
		{"http://127.0.0.1", "http://127.0.0.1/v1/messages", "", authValarSSO},
		{"https://user@gateway.invalid", "https://user@gateway.invalid/v1/messages", "", authValarSSO},
		{gateway + "?x=1", gatewayMessages, "", authValarSSO},
		{gateway + "#x", gatewayMessages, "", authValarSSO},
		{gateway + "/", gateway + "/" + messagesPath, "", authValarSSO},
		{gateway + "/a/..", gateway + "/a/.." + messagesPath, "", authValarSSO},
		{gateway + "/%61", gateway + "/%61" + messagesPath, "", authValarSSO},
		{gateway, "https://other.invalid/v1/messages", "", authValarSSO},
		{gateway, gatewayMessages, gateway + countTokensPath, authValarSSO},
		{gateway, gatewayMessages, "", "none"},
	} {
		t.Run(tc.base+tc.mode+tc.messages+tc.count, func(t *testing.T) {
			path := configFixture(t, func(s string) string {
				s = strings.Replace(s, "http://127.0.0.1:12345/native/messages", tc.messages, 1)
				s = strings.Replace(s, oauthFragment, `"mode":"`+tc.mode+`","gateway_base_url":"`+tc.base+`"`, 1)
				if tc.count != "" {
					s = strings.Replace(s, `"auth":`, `"count_tokens_url":"`+tc.count+`","auth":`, 1)
				}
				return s
			})
			if _, err := LoadConfig(path); err == nil {
				t.Fatal("accepted unsafe gateway")
			}
		})
	}
}
