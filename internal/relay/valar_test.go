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
		for _, k := range []string{localKeyHeader, "X-Api-Key", "Cookie", "X-Valar-Cli-Version"} {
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
