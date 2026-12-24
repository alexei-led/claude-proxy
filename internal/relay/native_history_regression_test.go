package relay

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNativeOnlyRouteRemovesScopedPlanHistory(t *testing.T) {
	got := make(chan string, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		got <- string(body)
		_, _ = io.WriteString(w, "{}")
	}))
	defer upstream.Close()
	cfg := testConfig(t)
	configureUpstream(t, cfg, upstream.URL, authBearer, false)
	server := newTestRelay(t, cfg)
	t.Cleanup(server.closeIdleConnections)
	body := `{"model":"exact-model","messages":[{"role":"assistant","content":[{"type":"thinking","thinking":"private fixture","signature":"claude-proxy:codex:v2:old:cpa:commentary:v1"},{"type":"text","text":"visible fixture"}]},{"role":"user","content":"continue"}]}`
	out := httptest.NewRecorder()
	server.ServeHTTP(out, request(http.MethodPost, messagesPath, body))
	if out.Code != http.StatusOK {
		t.Fatalf("status=%d", out.Code)
	}
	forwarded := <-got
	if strings.Contains(forwarded, "private fixture") || strings.Contains(forwarded, "claude-proxy:codex:") || !strings.Contains(forwarded, "visible fixture") {
		t.Fatal("native-only route forwarded foreign plan history")
	}
}
