package relay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

const historyResult = `{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_read","content":"module project"}]}`

func TestPlanHistoryCrossProviderToolTurn(t *testing.T) {
	// Synthetic Fernet-shaped reasoning. The bundled translator checks this
	// envelope before replaying it as OpenAI encrypted_content.
	envelope := make([]byte, 89)
	envelope[0] = 0x80
	sig := base64.RawURLEncoding.EncodeToString(envelope)
	reasoning := `{"type":"reasoning","summary":[{"type":"summary_text","text":"summary"}],"encrypted_content":"` + sig + `"}`
	tool := `{"type":"function_call","call_id":"call_read","name":"Read","arguments":"{\"file\":\"go.mod\"}"}`
	events := "data: " + `{"type":"response.created","response":{"id":"r1","model":"exact-model"}}` + "\n\n" +
		"data: " + `{"type":"response.output_item.done","item":` + reasoning + `}` + "\n\n" +
		"data: " + `{"type":"response.completed","response":{"id":"r1","model":"exact-model","output":[` + reasoning + "," + tool + `]}}` + "\n\n"
	var history string
	for _, stream := range []bool{false, true} {
		out := httptest.NewRecorder()
		writer := &responseSummary{ResponseWriter: out}
		if err := writePlanEvents(t.Context(), writer, strings.NewReader(events), testModel, []byte(planBody), nil, stream, planScopedPrefix+"one:"); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.Body.String(), planScopedPrefix+"one:"+sig) {
			t.Fatal("signature marker missing from translated plan response")
		}
		if !stream {
			history = `{"model":"exact-model","messages":[{"role":"user","content":"read file"},` + out.Body.String() + `,` + historyResult + `]}`
		}
	}
	if !strings.Contains(history, planScopedPrefix+"one:"+sig) {
		t.Fatal("Codex output was not namespaced")
	}
	converted, err := planRequest(t.Context(), testModel, rewritePlanHistory([]byte(history), planScopedPrefix+"one:"), "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"encrypted_content":"` + sig + `"`, `"type":"function_call"`, `"type":"function_call_output"`, `"call_id":"call_read"`} {
		if !bytes.Contains(converted, []byte(want)) {
			t.Fatalf("missing %s in %s", want, converted)
		}
	}
	for _, other := range []string{planScopedPrefix + "two:", ""} {
		replay := string(rewritePlanHistory([]byte(history), other))
		if strings.Contains(replay, sig) || strings.Contains(replay, `"thinking"`) || !strings.Contains(replay, `"tool_use"`) || !strings.Contains(replay, historyResult) {
			t.Fatalf("wrong reasoning or tool history on account switch: %s", replay)
		}
	}
	var received []byte
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var e error
		received, e = io.ReadAll(r.Body)
		if e != nil {
			t.Error(e)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer fake.Close()
	cfg := testConfig(t)
	dest, err := url.Parse(fake.URL)
	if err != nil {
		t.Fatal(err)
	}
	cfg.models[testModel].upstream.messages = dest
	cfg.models["gpt"] = model{upstream: &upstream{mode: planMode}}
	srv := newTestRelay(t, cfg)
	defer srv.transport.CloseIdleConnections()
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, request(http.MethodPost, messagesPath, history))
	if rec.Code != http.StatusOK || bytes.Contains(received, []byte(sig)) || bytes.Contains(received, []byte("summary")) || !bytes.Contains(received, []byte(`"type":"tool_use"`)) || !bytes.Contains(received, []byte(`"file":"go.mod"`)) || !bytes.Contains(received, []byte(historyResult)) {
		t.Fatalf("native replay: status=%d, body=%s", rec.Code, received)
	}
}

func TestPlanHistoryEditsOnlyAssistantReasoning(t *testing.T) {
	raw := `{ "unknown":42, "messages":[{"role":"assistant","content":[{"type":"thinking","signature":"native"}]},{"role":"user","content":"claude-proxy:codex:v1: text literal"}] }`
	if got := nativePlanHistory([]byte(raw)); string(got) != raw {
		t.Fatalf("native payload changed: %s", got)
	}
	raw = `{"messages":[{"role":"assistant","content":[{"type":"thinking","signature":"claude-proxy:codex:v1:"}]},{"role":"user","content":"next"}]}`
	if got := string(nativePlanHistory([]byte(raw))); got != `{"messages":[{"role":"user","content":"next"}]}` {
		t.Fatalf("empty thinking-only assistant turn retained: %s", got)
	}
}

func TestPlanHistoryStreamSignatures(t *testing.T) {
	const start = "event: content_block_start\ndata: " + `{"type":"content_block_start","index":3,"content_block":{"type":"thinking","thinking":""}}` + "\n\n"
	const signature = "event: content_block_delta\ndata: " + `{"type":"content_block_delta","index":3,"delta":{"type":"signature_delta","signature":"encrypted"}}` + "\n\n"
	const stop = "event: content_block_stop\ndata: " + `{"type":"content_block_stop","index":3}` + "\n\n"
	for _, upstream := range []string{"", "encrypted"} {
		stream := planStreamHistory{prefix: planScopedPrefix + "one:"}
		frame := start
		if upstream != "" {
			frame += signature
		}
		out := string(stream.mark([]byte(frame), nil)) + string(stream.mark([]byte(stop), nil))
		if strings.Count(out, planScopedPrefix) != 1 || !strings.Contains(out, planScopedPrefix+"one:"+upstream) || !strings.HasSuffix(out, stop) {
			t.Fatalf("signature/stop order: %s", out)
		}
		for line := range strings.SplitSeq(out, "\n") {
			if v, ok := strings.CutPrefix(line, "data: "); ok && !json.Valid([]byte(v)) {
				t.Fatalf("bad SSE JSON: %s", v)
			}
		}
	}
}
