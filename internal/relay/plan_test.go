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

	"github.com/alexei-led/claude-proxy/internal/chatgpt"
)

const planBody = `{"model":"exact-model","max_tokens":512,"messages":[{"role":"assistant","content":[{"type":"tool_use","id":"call_read","name":"Read","input":{"file":"go.mod"}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_read","content":"module example"}]}]}`

func planRegistration(t *testing.T, access string) string {
	t.Helper()
	dir := t.TempDir()
	// #nosec G302 -- a private directory needs owner traversal.
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(map[string]any{"Access": access, "Client": "oaiapp_test", "Subject": "subject", "Expires": time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "registration.json"), data, 0600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func assertNoCodexFields(t *testing.T, r *http.Request, body []byte) {
	t.Helper()
	if r.Header.Get("Session-Id") != "" || strings.Contains(string(body), `"prompt_cache_key":`) {
		t.Error("Codex cache identity sent to chatgpt_plan")
	}
	if strings.Contains(string(body), `"service_tier":`) {
		t.Error("Codex service tier sent to chatgpt_plan")
	}
}

func TestPlanRouteRejectsServiceTier(t *testing.T) {
	dir := planRegistration(t, "dummy-plan")
	path := configFixture(t, func(s string) string {
		return strings.NewReplacer(
			"http://127.0.0.1:12345/native/messages", planEndpoint,
			oauthFragment, `"mode":"chatgpt_plan","account_dir":"`+dir+`"`,
			nativeReference, nativeReference+`,"service_tier":"priority"`,
		).Replace(s)
	})
	if _, err := LoadConfig(path); err == nil {
		t.Fatal("ChatGPT plan accepted a Codex tier")
	}
}

func TestPlanRoute(t *testing.T) {
	personal := planRegistration(t, "dummy-plan")
	work := planRegistration(t, "dummy-work")
	path := configFixture(t, func(s string) string {
		return strings.NewReplacer(
			`"upstreams":{`, `"upstreams":{"work":{"messages_url":"`+planEndpoint+`","auth":{"mode":"chatgpt_plan","account_dir":"`+work+`"}},`,
			`"models":{`, `"models":{"work/gpt":{"upstream":"work","upstream_model":"exact-model"},"personal/gpt":{"upstream":"native","upstream_model":"exact-model"},`,
			"http://127.0.0.1:12345/native/messages", planEndpoint,
			oauthFragment, `"mode":"chatgpt_plan","account_dir":"`+personal+`"`).Replace(s)
	})
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	srv := newTestRelay(t, cfg)
	catalogReply := httptest.NewRecorder()
	srv.ServeHTTP(catalogReply, request(http.MethodGet, modelsPath, ""))
	for _, id := range []string{"work/gpt", "personal/gpt", testModel} {
		if catalogReply.Code != http.StatusOK || !strings.Contains(catalogReply.Body.String(), `"id":"`+id+`"`) {
			t.Fatalf("missing catalog entry %s: %s", id, catalogReply.Body.String())
		}
	}
	started, canceled := make(chan struct{}), make(chan struct{})
	fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		if r.URL.RequestURI() != "/v1/responses" || r.Header.Get(localKeyHeader) != "" || r.Header.Get("X-Api-Key") != "" {
			t.Error("wrong upstream request or credentials")
		}
		body, e := io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
			return
		}
		wantAuth := "Bearer dummy-plan"
		if strings.Contains(string(body), "work-agent") {
			wantAuth = "Bearer dummy-work"
		}
		if r.Header.Get("Authorization") != wantAuth || !strings.Contains(string(body), `"model":"exact-model"`) {
			t.Error("request used wrong subscription or upstream model")
		}
		if strings.Contains(string(body), "work-agent-quota") {
			w.WriteHeader(http.StatusTooManyRequests)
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
		assertNoCodexFields(t, r, body)
		_, _ = io.WriteString(w, "data: "+`{"type":"response.created","response":{"id":"resp_test","model":"exact-model"}}`+"\n\n")
		_, _ = io.WriteString(w, "data: "+`{"type":"response.completed","response":{"id":"resp_test","model":"exact-model","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`+"\n\n")
	}))
	t.Cleanup(fake.Close)
	pool := x509.NewCertPool()
	pool.AddCert(fake.Certificate())
	srv.transport.TLSClientConfig.RootCAs = pool
	srv.transport.TLSClientConfig.ServerName = testTLSServerName
	srv.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, fake.Listener.Addr().String())
	}
	t.Cleanup(srv.transport.CloseIdleConnections)
	t.Run("work quota stays on work", func(t *testing.T) {
		t.Parallel()
		req := strings.NewReplacer(testModel, "work/gpt", "module example", "work-agent-quota").Replace(planBody)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, request(http.MethodPost, messagesPath, req))
		if w.Code != http.StatusTooManyRequests {
			t.Fatalf("work quota status = %d", w.Code)
		}
	})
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
			alias := "personal/gpt"
			body := strings.Replace(planBody, "{", `{"service_tier":"priority","metadata":{"user_id":"{\"session_id\":\"plan-session\"}"},`, 1)
			if i >= 2 {
				alias = "work/gpt"
				body = strings.Replace(body, "module example", "work-agent", 1)
			}
			body = strings.Replace(body, testModel, alias, 1)
			want := "done"
			if i%2 == 0 {
				body = strings.Replace(body, "{", `{"stream":true,`, 1)
				want = "message_stop"
			}
			req := request(http.MethodPost, messagesPath+"?beta=true", body)
			req.Header.Set("X-Api-Key", "unused-client-key")
			w := httptest.NewRecorder()
			srv.ServeHTTP(w, req)
			if w.Code != 200 || !strings.Contains(w.Body.String(), want) || !strings.Contains(w.Body.String(), `"model":"`+alias+`"`) {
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
	err := writePlanEvents(t.Context(), w, strings.NewReader("data: {\"type\":\"response.created\"}\n\n"), testModel, []byte(planBody), nil, true, planScopedPrefix+"one:")
	if err == nil {
		t.Fatal("truncated stream accepted")
	}
}

func TestPlanFailureBeforeAndAfterOutput(t *testing.T) {
	const (
		preamble = "data: " + `{"type":"response.created","response":{"id":"r1"}}` + "\n\n" +
			"data: " + `{"type":"response.in_progress","response":{"id":"r1"}}` + "\n\n" +
			"data: " + `{"type":"response.metadata"}` + "\n\n"
		output = preamble + "data: " + `{"type":"response.output_item.added","output_index":0,"item":{"type":"message","id":"m1","role":"assistant","content":[]}}` + "\n\n"
	)
	for _, tc := range []struct {
		name, event, kind, message, code string
		status                           int
	}{
		{"quota", `{"type":"response.failed","response":{"error":{"code":"subscription_sharing_usage_limit_exceeded","message":"private detail"}}}`, "rate_limit_error", planFailedMessage, "subscription_sharing_usage_limit_exceeded", 429},
		{"context", `{"type":"error","sequence_number":3,"error":{"message":"private detail","type":"invalid_request_error","param":"input","code":"context_length_exceeded"}}`, "invalid_request_error", "Prompt is too long", "context_length_exceeded", 400},
		{"unmapped code", `{"type":"error","error":{"message":"private detail","type":"server_error","code":"server_is_overloaded"}}`, "api_error", planFailedMessage, "server_is_overloaded", 502},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, run := range []struct {
				prefix string
				stream bool
				status int
			}{{"", true, tc.status}, {preamble, true, tc.status}, {preamble, false, tc.status}, {output, true, 200}} {
				recorder := httptest.NewRecorder()
				w := &responseSummary{ResponseWriter: recorder}
				src := strings.NewReader(run.prefix + "data: " + tc.event + "\n\n")
				if err := writePlanEvents(t.Context(), w, src, testModel, []byte(planBody), nil, run.stream, planScopedPrefix+"one:"); err != nil {
					t.Fatal(err)
				}
				body := recorder.Body.String()
				if w.status != run.status || strings.Contains(body, "event: error") != (run.status == 200) {
					t.Errorf("status=%d, want %d: %s", w.status, run.status, body)
				}
				if strings.Contains(body, "private detail") || !strings.Contains(body, tc.kind) || !strings.Contains(body, tc.message) {
					t.Errorf("wrong or unredacted error: %s", body)
				}
				if w.failureCode != tc.code {
					t.Errorf("logged code %q, want %q", w.failureCode, tc.code)
				}
			}
		})
	}
}

func TestPlanTerminalIntegrity(t *testing.T) {
	const created = "data: " + `{"type":"response.created","response":{"id":"r1","model":"model"}}` + "\n\n"
	for _, tc := range []struct{ name, event string }{
		{"missing response", `{"type":"response.completed"}`},
		{"different response", `{"type":"response.completed","response":{"id":"r2","output":[]}}`},
		{"failed status", `{"type":"response.completed","response":{"id":"r1","status":"failed","output":[]}}`},
		{"absent output", `{"type":"response.completed","response":{"id":"r1"}}`},
		{"interrupted arguments", `{"type":"response.output_item.done","item":{"type":"function_call","call_id":"call","name":"Read","arguments":"{"}}`},
		{"invalid terminal arguments", `{"type":"response.completed","response":{"id":"r1","output":[{"type":"function_call","call_id":"call","name":"Read","arguments":"{"}]}}`},
		{"unfinished tool", `{"type":"response.incomplete","response":{"id":"r1","incomplete_details":{"reason":"max_output_tokens"},"output":[{"type":"function_call","call_id":"call","name":"Read","arguments":"{}"}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, stream := range []bool{false, true} {
				recorder := httptest.NewRecorder()
				w := &responseSummary{ResponseWriter: recorder}
				err := writePlanEvents(t.Context(), w, strings.NewReader(created+"data: "+tc.event+"\n\n"), testModel, []byte(planBody), nil, stream, planScopedPrefix+"one:")
				if err == nil || strings.Contains(recorder.Body.String(), "message_stop") || strings.Contains(recorder.Body.String(), `"stop_reason":"tool_use"`) {
					t.Fatalf("incomplete output acknowledged, stream=%t", stream)
				}
			}
		})
	}
}

func TestPlanToolArgumentsIsolatedAcrossAgents(t *testing.T) {
	for _, agent := range []string{"alice", "bob"} {
		t.Run(agent, func(t *testing.T) {
			t.Parallel()
			src := strings.NewReader(strings.Join([]string{
				`data: {"type":"response.created","response":{"id":"` + agent + `","model":"model"}}`,
				`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call_` + agent + `","name":"Read","arguments":""}}`,
				`data: {"type":"response.function_call_arguments.delta","item_id":"fc","output_index":0,"delta":"{\"path\":"}`,
				`data: {"type":"response.function_call_arguments.delta","item_id":"fc","output_index":0,"delta":"\"` + agent + `\"}"}`,
				`data: {"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call_` + agent + `","name":"Read","arguments":"{\"path\":\"` + agent + `\"}"}}`,
				`data: {"type":"response.completed","response":{"id":"` + agent + `","model":"model","output":[{"type":"function_call","call_id":"call_` + agent + `","name":"Read","arguments":"{\"path\":\"` + agent + `\"}"}]}}`,
			}, "\n\n") + "\n\n")
			out := httptest.NewRecorder()
			w := &responseSummary{ResponseWriter: out}
			if err := writePlanEvents(t.Context(), w, src, testModel, []byte(planBody), nil, true, planScopedPrefix+"one:"); err != nil {
				t.Fatal(err)
			}
			var arguments strings.Builder
			var toolStarts int
			for line := range strings.SplitSeq(out.Body.String(), "\n") {
				data, ok := strings.CutPrefix(line, "data: ")
				if !ok {
					continue
				}
				var event struct {
					Type  string                          `json:"type"`
					Block struct{ Type, ID, Name string } `json:"content_block"`
					Delta struct {
						Partial string `json:"partial_json"`
					} `json:"delta"`
				}
				if err := json.Unmarshal([]byte(data), &event); err != nil {
					t.Fatal(err)
				}
				if event.Block.Type == "tool_use" {
					toolStarts++
					if event.Block.ID != "call_"+agent || event.Block.Name != "Read" {
						t.Fatalf("wrong tool call: %+v", event.Block)
					}
				}
				arguments.WriteString(event.Delta.Partial)
			}
			if toolStarts != 1 || arguments.String() != `{"path":"`+agent+`"}` || !strings.Contains(out.Body.String(), `"stop_reason":"tool_use"`) {
				t.Fatalf("incorrect tool result %s", out.Body.String())
			}
		})
	}
}

func TestPlanTransportFailureStatus(t *testing.T) {
	if got := upstreamFailureStatus(t.Context(), chatgpt.ErrUnavailable); got != http.StatusServiceUnavailable {
		t.Errorf("refresh service outage classified %d", got)
	}
	if got := upstreamFailureStatus(t.Context(), chatgpt.ErrLogin); got != http.StatusUnauthorized {
		t.Errorf("missing plan grant classified %d", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if got := upstreamFailureStatus(ctx, context.Canceled); got != statusClientClosed {
		t.Errorf("client cancellation classified %d", got)
	}
	if got := upstreamFailureStatus(t.Context(), context.DeadlineExceeded); got != http.StatusGatewayTimeout {
		t.Errorf("upstream timeout classified %d", got)
	}
}
