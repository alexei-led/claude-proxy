package relay

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

const planBody = `{"model":"exact-model","max_tokens":512,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_read","name":"Read","input":{"file":"go.mod"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_read","content":"module example"}]}]}`

func TestPlanRoute(t *testing.T) {
	dir := t.TempDir()
	// #nosec G302 -- a private directory needs owner traversal.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"Access": "dummy-plan", "Client": "oaiapp_test", "Subject": "subject", "Expires": time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "registration.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	path := configFixture(t, func(s string) string {
		return strings.NewReplacer("http://127.0.0.1:12345/native/messages", planEndpoint, oauthFragment, `"mode":"chatgpt_plan","account_dir":"`+dir+`"`).Replace(s)
	})
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestRelay(t, cfg)
	started, canceled := make(chan struct{}), make(chan struct{})
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RequestURI() != "/v1/responses" || r.Header.Get("Authorization") != "Bearer dummy-plan" || r.Header.Get(localKeyHeader) != "" || r.Header.Get("X-Api-Key") != "" {
			t.Error("wrong upstream request or credentials")
		}
		body, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
			return
		}
		if strings.Contains(string(body), "cancel-this-agent") {
			close(started)
			<-r.Context().Done()
			close(canceled)
			return
		}
		for _, want := range []string{`"store":false`, `"stream":true`, `"function_call_output"`, `"call_read"`} {
			if !strings.Contains(string(body), want) {
				t.Errorf("missing %s in %s", want, body)
			}
		}
		if strings.Contains(string(body), "max_output_tokens") {
			t.Error("plan-incompatible field")
		}
		_, _ = io.WriteString(w, "data: "+`{"type":"response.created","response":{"id":"resp_test","model":"exact-model"}}`+"\n\n")
		_, _ = io.WriteString(w, "data: "+`{"type":"response.completed","response":{"id":"resp_test","model":"exact-model","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`+"\n\n")
	}))
	t.Cleanup(fake.Close)
	pool := x509.NewCertPool()
	pool.AddCert(fake.Certificate())
	srv.transport.TLSClientConfig.RootCAs = pool
	srv.transport.TLSClientConfig.ServerName = "example.com"
	srv.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, fake.Listener.Addr().String())
	}
	t.Cleanup(srv.transport.CloseIdleConnections)
	t.Run("cancel agent", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		req := request(http.MethodPost, messagesPath, strings.Replace(planBody, "module example", "cancel-this-agent", 1)).WithContext(ctx)
		finished := make(chan struct{})
		go func() { srv.ServeHTTP(httptest.NewRecorder(), req); close(finished) }()
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("agent did not reach upstream")
		}
		cancel()
		deadline := time.After(2 * time.Second)
		select {
		case <-canceled:
		case <-deadline:
			t.Fatal("cancellation did not reach the upstream")
		}
		select {
		case <-finished:
		case <-deadline:
			t.Fatal("agent did not release the forwarding slot")
		}
	})
	for i := range 4 {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			t.Parallel()
			body := planBody
			want := "done"
			if i%2 == 0 {
				body = strings.Replace(body, "{", `{"stream":true,`, 1)
				want = "message_stop"
			}
			req := request(http.MethodPost, messagesPath+"?beta=true", body)
			req.Header.Set("X-Api-Key", "unused-client-key")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != 200 || !strings.Contains(w.Body.String(), want) {
				t.Errorf("status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}
func TestPlanRejectsDifferentDestination(t *testing.T) {
	p := configFixture(t, func(s string) string {
		return strings.Replace(s, oauthFragment, `"mode":"chatgpt_plan","account_dir":"private"`, 1)
	})
	if _, err := LoadConfig(p); err == nil {
		t.Fatal("accepted a different destination for the plan token")
	}
}
func TestPlanInterruptedStream(t *testing.T) {
	w := &responseSummary{ResponseWriter: httptest.NewRecorder()}
	err := writePlanEvents(t.Context(), w, strings.NewReader("data: {\"type\":\"response.created\"}\n\n"), testModel, []byte(planBody), nil, true)
	if err == nil {
		t.Fatal("truncated stream accepted")
	}
}

func TestPlanQuotaErrorBeforeAndAfterFirstEvent(t *testing.T) {
	const failure = "data: " + `{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"private detail"}}}` + "\n\n"
	for _, begun := range []bool{false, true} {
		src := failure
		if begun {
			src = "data: " + `{"type":"response.created","response":{"id":"r1"}}` + "\n\n" + src
		}
		recorder := httptest.NewRecorder()
		w := &responseSummary{ResponseWriter: recorder}
		if err := writePlanEvents(t.Context(), w, strings.NewReader(src), testModel, []byte(planBody), nil, true); err != nil {
			t.Fatal(err)
		}
		if begun && (w.status != 200 || !strings.Contains(recorder.Body.String(), "event: error")) || !begun && w.status != 429 {
			t.Errorf("unexpected failure: %d %s", w.status, recorder.Body.String())
		}
		if strings.Contains(recorder.Body.String(), "private detail") || !strings.Contains(recorder.Body.String(), "rate_limit_error") {
			t.Fatal("quota error missing or unredacted")
		}
	}
}
