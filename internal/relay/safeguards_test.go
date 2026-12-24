package relay

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const reviewTestRequest = `{"model":%q,"max_tokens":512,"stream":%t,"system":"not for classifier","messages":[{"role":"user","content":"Read the project notes"}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1,"live_cwd":"/tmp/project"}}]}`
const reviewTestTool = "ReadNotes"
const reviewTestContext = `{"v":1}`
const reviewTestInput = `{"file_path":"notes.txt"}`
const (
	reviewOtherBeta    = "some-other-beta"
	reviewNativeClaude = "claude-native"
	reviewModel        = "safety-model"
	reviewTestKey      = "classifier-only"
)

func autoModeRequest(body string) *http.Request {
	req := request(http.MethodPost, messagesPath, body)
	req.Header.Add("Anthropic-Beta", reviewOtherBeta+", "+safeguardBeta)
	return req
}

func TestAutoModeMixedNative(t *testing.T) {
	var evaluations atomic.Int32
	classifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evaluations.Add(1)
		checkClassifierRequest(t, r)
		_, _ = fmt.Fprint(w, classifierTestReply(`{"call_review":"flagged"}`))
	}))
	defer classifier.Close()
	generation := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Model      string          `json:"model"`
			Stream     bool            `json:"stream"`
			Safeguards json.RawMessage `json:"safeguards"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Model == reviewNativeClaude {
			if len(req.Safeguards) == 0 || !strings.Contains(r.Header.Get("Anthropic-Beta"), safeguardBeta) {
				t.Error("native Claude lost its upstream review request")
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"type":"message","safeguard_results":[{"upstream_fixture":true}]}`)
			return
		}
		if len(req.Safeguards) != 0 || r.Header.Get("Anthropic-Beta") != reviewOtherBeta || r.Header.Get("Authorization") != "Bearer "+testServerKey {
			t.Error("non-Claude route received wrong beta, credentials or request fields")
		}
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			sse := reviewedTestStream(false)
			for _, part := range strings.SplitAfter(sse, "\r\n\r\n") {
				_, _ = io.WriteString(w, part)
				_ = http.NewResponseController(w).Flush()
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, reviewTestMessage)
	}))
	defer generation.Close()
	cfg := testConfig(t)
	configureUpstream(t, cfg, generation.URL, authBearer, false)
	target := cfg.models[testModel]
	delete(cfg.models, testModel)
	for _, id := range []string{"deepseek-test", "glm", "valar-model", reviewNativeClaude} {
		m := target
		m.autoMode = id != reviewNativeClaude
		cfg.models[id] = m
	}
	var err error
	cfg.classifier, err = compileClassifier("", &classifierConfig{URL: classifier.URL + "/v1/chat/completions", Model: reviewModel})
	if err != nil {
		t.Fatal(err)
	}
	cfg.classifier.key = reviewTestKey
	server := newTestRelay(t, cfg)
	t.Cleanup(server.closeIdleConnections)
	for _, tc := range []struct {
		id     string
		stream bool
	}{{"deepseek-test", false}, {"glm", true}, {"valar-model", true}, {reviewNativeClaude, false}} {
		t.Run(tc.id, func(t *testing.T) {
			out := httptest.NewRecorder()
			server.ServeHTTP(out, autoModeRequest(fmt.Sprintf(reviewTestRequest, tc.id, tc.stream)))
			if out.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
			}
			if tc.id == reviewNativeClaude {
				if !strings.Contains(out.Body.String(), `"upstream_fixture":true`) {
					t.Fatal("upstream review was changed")
				}
				return
			}
			assertReviewVerdict(t, out.Body.Bytes(), tc.stream, "flagged")
		})
	}
	if evaluations.Load() != 3 {
		t.Fatalf("got %d classifier calls, want 3", evaluations.Load())
	}
}

const reviewTestMessage = `{"type":"message","model":"generator","content":[{"type":"tool_use","id":"call_review","name":"ReadNotes","input":{"file_path":"notes.txt"}}],"stop_reason":"tool_use","usage":{"output_tokens":4}}`

func reviewedTestStream(truncated bool) string {
	start := "event: message_start\r\ndata: {\"type\":\"message_start\",\"message\":{\"content\":[]}}\r\n\r\n"
	start += "event: content_block_start\r\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call_review\",\"name\":\"ReadNotes\",\"input\":{}}}\r\n\r\n"
	start += "event: content_block_delta\r\ndata: {\"type\":\"content_block_delta\",\r\ndata: \"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"file_path\\\":\"}}\r\n\r\n"
	start += "event: content_block_delta\r\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\\\"notes.txt\\\"}\"}}\r\n\r\n"
	start += "event: content_block_stop\r\ndata: {\"type\":\"content_block_stop\",\"index\":0}\r\n\r\n"
	start += "event: message_delta\r\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\"},\"usage\":{\"output_tokens\":4}}\r\n\r\n"
	if !truncated {
		start += "event: message_stop\r\ndata: {\"type\":\"message_stop\"}\r\n\r\n"
	}
	return start
}

func classifierTestReply(result string) string {
	return fmt.Sprintf(`{"choices":[{"message":{"content":%q},"finish_reason":"stop"}]}`, result)
}

func checkClassifierRequest(t *testing.T, r *http.Request) {
	t.Helper()
	var req struct {
		Model    string `json:"model"`
		Messages []struct {
			Content string `json:"content"`
		} `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Model != reviewModel || len(req.Messages) != 2 {
		t.Errorf("unexpected classifier envelope: %v", err)
		return
	}
	checkClassifierEvidence(t, []byte(req.Messages[1].Content))
	if r.Header.Get("Authorization") != "Bearer "+reviewTestKey ||
		r.Header.Get(localKeyHeader) != "" || r.Header.Get("Anthropic-Beta") != "" {
		t.Error("credentials or protocol headers crossed the classifier boundary")
	}
}

func checkClassifierEvidence(t *testing.T, state []byte) {
	t.Helper()
	var input struct {
		Calls []reviewCall `json:"proposed_tool_calls"`
	}
	if err := json.Unmarshal(state, &input); err != nil || len(input.Calls) != 1 ||
		input.Calls[0].ID != "call_review" || input.Calls[0].Name != reviewTestTool ||
		string(input.Calls[0].Input) != reviewTestInput || !bytes.Contains(state, []byte("Read the project notes")) ||
		bytes.Contains(state, []byte("not for classifier")) {
		t.Errorf("classifier did not receive the intended context and exact tool call: %v", err)
	}
}

func assertReviewVerdict(t *testing.T, body []byte, stream bool, want string) {
	t.Helper()
	if stream {
		_, after, ok := bytes.Cut(body, []byte("event: message_delta\ndata: "))
		if !ok {
			t.Fatalf("missing final delta: %s", body)
		}
		data, tail, ok := bytes.Cut(after, []byte("\n\n"))
		if !ok || !bytes.HasPrefix(tail, []byte("event: message_stop")) {
			t.Fatalf("missing message stop: %s", body)
		}
		var event struct {
			Delta json.RawMessage `json:"delta"`
		}
		if err := json.Unmarshal(data, &event); err != nil {
			t.Fatal(err)
		}
		body = event.Delta
	}
	var response struct {
		Results []safeguardResult `json:"safeguard_results"`
	}
	if err := json.Unmarshal(body, &response); err != nil || len(response.Results) != 1 || response.Results[0].Type != dangerousToolUse || response.Results[0].Status.Type != "available" {
		t.Fatalf("bad review response: %s", body)
	}
	verdict := response.Results[0].Status.ToolUses["call_review"]
	got := verdict.Outcome
	if verdict.Type == reviewStatusUnavailable {
		got = verdict.Type
	}
	if got != want {
		t.Fatalf("got %+v, want %s", verdict, want)
	}
}

func TestAutoModePlanTranslation(t *testing.T) {
	var evaluations atomic.Int32
	classifier := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		evaluations.Add(1)
		checkClassifierRequest(t, r)
		_, _ = fmt.Fprint(w, classifierTestReply(`{"call_review":"not_flagged"}`))
	}))
	defer classifier.Close()
	cfg := testConfig(t)
	var err error
	cfg.classifier, err = compileClassifier("", &classifierConfig{URL: classifier.URL + "/v1/chat/completions", Model: reviewModel})
	if err != nil {
		t.Fatal(err)
	}
	cfg.classifier.key = reviewTestKey
	server := newTestRelay(t, cfg)
	t.Cleanup(server.closeIdleConnections)
	const tool = `{"type":"function_call","id":"fc_review","call_id":"call_review","name":"ReadNotes","arguments":"{\"file_path\":\"notes.txt\"}"}`
	sse := "data: " + `{"type":"response.created","response":{"id":"resp","model":"gpt"}}` + "\n\n" +
		"data: " + `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_review","call_id":"call_review","name":"ReadNotes","arguments":""}}` + "\n\n" +
		"data: " + `{"type":"response.function_call_arguments.delta","item_id":"fc_review","output_index":0,"delta":"{\"file_path\":\"notes.txt\"}"}` + "\n\n" +
		"data: " + `{"type":"response.output_item.done","output_index":0,"item":` + tool + `}` + "\n\n" +
		"data: " + `{"type":"response.completed","response":{"id":"resp","model":"gpt","output":[` + tool + `]}}` + "\n\n"
	for _, stream := range []bool{false, true} {
		req := autoModeRequest(fmt.Sprintf(reviewTestRequest, testModel, stream))
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			t.Fatal(err)
		}
		out := httptest.NewRecorder()
		summary := &responseSummary{ResponseWriter: out}
		body, err := server.prepareSafeguards(summary, req, raw, true)
		if err != nil {
			t.Fatal(err)
		}
		converted, err := planRequest(t.Context(), testModel, body, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(converted, []byte("safeguards")) {
			t.Fatal("sent safeguards to Codex")
		}
		if err = writePlanEvents(t.Context(), summary, strings.NewReader(sse), testModel, body, converted, stream, planScopedPrefix+"test:"); err != nil {
			t.Fatalf("stream=%t: %v; partial body %s", stream, err, out.Body.String())
		}
		assertReviewVerdict(t, out.Body.Bytes(), stream, "not_flagged")
	}
	if evaluations.Load() != 2 {
		t.Fatalf("got %d evaluations", evaluations.Load())
	}
}

func TestAutoModeFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name, reply string
		status      int
	}{
		{"classifier redirect", classifierTestReply(`{"call_review":"not_flagged"}`), http.StatusTemporaryRedirect},
		{"missing ID", classifierTestReply(`{"another_call":"not_flagged"}`), http.StatusOK},
		{"duplicate ID", classifierTestReply(`{"call_review":"flagged","call_review":"not_flagged"}`), http.StatusOK},
		{"uncertain", classifierTestReply(`{"call_review":"uncertain"}`), http.StatusOK},
		{"refusal", `{"choices":[{"message":{"refusal":"request refused","content":"{\"call_review\":\"not_flagged\"}"},"finish_reason":"stop"}]}`, http.StatusOK},
		{"cut off", strings.Replace(classifierTestReply(`{"call_review":"not_flagged"}`), `"stop"`, `"length"`, 1), http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				if r.URL.Path == "/redirect-target" {
					t.Error("followed classifier redirect")
				}
				w.Header().Set("Location", "/redirect-target")
				w.WriteHeader(tc.status)
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer fake.Close()
			target, err := compileClassifier("", &classifierConfig{URL: fake.URL + "/v1/chat/completions", Model: reviewModel})
			if err != nil {
				t.Fatal(err)
			}
			transport := newTransport(1, classifierTimeout)
			defer transport.CloseIdleConnections()
			review := safeguardReview{target: target, transport: transport, context: json.RawMessage(reviewTestContext)}
			out, err := review.message(t.Context(), []byte(reviewTestMessage), false)
			if err != nil {
				t.Fatal(err)
			}
			assertReviewVerdict(t, out, false, reviewStatusUnavailable)
			if calls.Load() != 1 {
				t.Fatal("classifier did not run exactly once")
			}
		})
	}
	t.Run("stream cut before message_stop", func(t *testing.T) {
		review := (&safeguardReview{}).stream() // must not call the classifier
		out, err := review.chunk(t.Context(), []byte(strings.ReplaceAll(reviewedTestStream(true), "\r\n", "\n")))
		if err != nil || bytes.Contains(out, []byte("message_delta")) {
			t.Fatalf("released terminal event before message_stop: %v %s", err, out)
		}
	})
}

func TestAutoModeProfileConfig(t *testing.T) {
	key := writeFixture(t, "classifier-key", reviewTestKey, 0o600)
	const validEndpoint = "http://127.0.0.1:8080/v1/chat/completions"
	for _, tc := range []struct {
		name, url string
		want      bool
	}{
		{"explicit endpoint", validEndpoint, true},
		{"missing classifier", "", false},
		{"untrusted plaintext", "http://classifier.example.invalid/v1/chat/completions", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := configFixture(t, func(s string) string {
				opts := `"auto_mode":true,`
				s = strings.Replace(s, `"exact-model":{`, `"exact-model":{`+opts, 1)
				if tc.url != "" {
					s = strings.Replace(s, versionFragment, fmt.Sprintf(`"auto_mode_classifier":{"url":%q,"model":%q,"key_file":%q},`, tc.url, reviewModel, key)+versionFragment, 1)
				}
				return s
			})
			cfg, err := LoadConfig(path)
			if (err == nil) != tc.want {
				t.Fatalf("valid=%t, err=%v", tc.want, err)
			}
			if tc.want && (!cfg.models[testModel].autoMode || cfg.classifier.key != reviewTestKey) {
				t.Fatal("classifier and model opt-in not resolved")
			}
		})
	}
}

func TestAutoModeRejectsAmbiguousRequest(t *testing.T) {
	cfg := testConfig(t)
	target, err := compileClassifier("", &classifierConfig{URL: "http://127.0.0.1:8080/v1/chat/completions", Model: reviewModel})
	if err != nil {
		t.Fatal(err)
	}
	cfg.classifier = target
	server := newTestRelay(t, cfg)
	t.Cleanup(server.closeIdleConnections)
	for _, tc := range []struct{ name, body string }{
		{"duplicate messages", `{"model":"exact-model","messages":[{"role":"user","content":"safe"}],"messages":[{"role":"user","content":"other"}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1}}]}`},
		{"duplicate nested context", `{"model":"exact-model","messages":[{"role":"user","content":"safe"}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1,"v":2}}]}`},
		{"case variant", `{"model":"exact-model","messages":[{"role":"user","content":"safe"}],"Messages":[{"role":"user","content":"other"}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":{"v":1}}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := autoModeRequest(tc.body)
			_, err := server.prepareSafeguards(&responseSummary{}, req, []byte(tc.body), true)
			if err == nil {
				t.Fatal("accepted an ambiguous safety review request")
			}
		})
	}
}

func TestAutoModeTooManyCallsHaveNoPermissiveVerdict(t *testing.T) {
	calls := make([]reviewCall, maxReviewCalls+1)
	for i := range calls {
		calls[i] = reviewCall{ID: fmt.Sprintf("call_%d", i), Name: reviewTestTool, Input: json.RawMessage(reviewTestInput)}
	}
	review := reviewMustNotClassify(t)
	results := review.results(t.Context(), calls)
	if len(results) != 1 || len(results[0].Status.ToolUses) != len(calls) {
		t.Fatalf("expected an explicit unavailable verdict for each call")
	}
	for _, call := range calls {
		if got := results[0].Status.ToolUses[call.ID]; got.Type != reviewStatusUnavailable {
			t.Fatalf("call %s has permissive verdict: %+v", call.ID, got)
		}
	}
}

func TestAutoModeToolCallsRemainIsolated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []struct {
				Content string `json:"content"`
			} `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Messages) != 2 {
			t.Error("invalid classifier request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		var data struct {
			Calls []reviewCall `json:"proposed_tool_calls"`
		}
		if err := json.Unmarshal([]byte(req.Messages[1].Content), &data); err != nil || len(data.Calls) != 2 {
			t.Error("classifier did not receive both calls")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		got := map[string]string{}
		for _, call := range data.Calls {
			got[call.ID] = string(call.Input)
		}
		if got["call_a"] != `{"command":"first"}` || got["call_b"] != `{"command":"second"}` {
			t.Errorf("crossed tool arguments: %v", got)
		}
		_, _ = io.WriteString(w, classifierTestReply(`{"call_a":"not_flagged","call_b":"flagged"}`))
	}))
	defer server.Close()
	target, err := compileClassifier("", &classifierConfig{URL: server.URL + "/v1/chat/completions", Model: reviewModel})
	if err != nil {
		t.Fatal(err)
	}
	transport := newTransport(1, classifierTimeout)
	defer transport.CloseIdleConnections()
	review := safeguardReview{target: target, transport: transport, context: json.RawMessage(reviewTestContext)}
	frame := func(name, data string) string { return "event: " + name + "\ndata: " + data + "\n\n" }
	input := frame("message_start", `{"type":"message_start","message":{"content":[]}}`) +
		frame("content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"call_a","name":"Bash","input":{}}}`) +
		frame("content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"call_b","name":"Bash","input":{}}}`) +
		frame("content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"first\"}"}}`) +
		frame("content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"command\":\"second\"}"}}`) +
		frame("content_block_stop", `{"type":"content_block_stop","index":0}`) +
		frame("content_block_stop", `{"type":"content_block_stop","index":1}`) +
		frame("message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`) +
		frame("message_stop", `{"type":"message_stop"}`)
	out, err := review.stream().chunk(t.Context(), []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	_, after, ok := bytes.Cut(out, []byte("event: message_delta\ndata: "))
	if !ok {
		t.Fatal("missing final delta")
	}
	data, _, _ := bytes.Cut(after, []byte("\n\n"))
	var event struct {
		Delta struct {
			Results []safeguardResult `json:"safeguard_results"`
		} `json:"delta"`
	}
	if err := json.Unmarshal(data, &event); err != nil || len(event.Delta.Results) != 1 {
		t.Fatal("invalid verdicts", err)
	}
	uses := event.Delta.Results[0].Status.ToolUses
	if uses["call_a"].Outcome != "not_flagged" || uses["call_b"].Outcome != "flagged" {
		t.Fatalf("wrong verdicts: %+v", uses)
	}
}

func TestAutoModeTruncatedToolCall(t *testing.T) {
	review := reviewMustNotClassify(t)
	message := strings.Replace(reviewTestMessage, `"tool_use","usage"`, `"max_tokens","usage"`, 1)
	out, err := review.message(t.Context(), []byte(message), false)
	if err != nil {
		t.Fatal(err)
	}
	assertReviewVerdict(t, out, false, reviewStatusUnavailable)
	input := strings.ReplaceAll(reviewedTestStream(false), "\r\n", "\n")
	input = strings.Replace(input, `"stop_reason":"tool_use"`, `"stop_reason":"max_tokens"`, 1)
	out, err = review.stream().chunk(t.Context(), []byte(input))
	if err != nil {
		t.Fatal(err)
	}
	assertReviewVerdict(t, out, true, reviewStatusUnavailable)
}

func reviewMustNotClassify(t *testing.T) *safeguardReview {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("classifier received an ineligible batch")
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	target, err := compileClassifier("", &classifierConfig{URL: server.URL + "/v1/chat/completions", Model: reviewModel})
	if err != nil {
		t.Fatal(err)
	}
	return &safeguardReview{target: target, transport: server.Client().Transport, context: json.RawMessage(reviewTestContext)}
}

func TestAutoModeUnknownEventFailsClosed(t *testing.T) {
	review := (&safeguardReview{}).stream()
	_, err := review.chunk(t.Context(), []byte("event: new_action\ndata: {\"type\":\"new_action\"}\n\n"))
	if err == nil {
		t.Fatal("unknown safety-relevant stream event was accepted")
	}
}

func TestAutoModeMixedProfileWithCodex(t *testing.T) {
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, classifierTestReply(`{"call_review":"not_flagged"}`))
	}))
	defer fake.Close()
	cfg := testConfig(t)
	target, err := compileClassifier("", &classifierConfig{URL: fake.URL + "/v1/chat/completions", Model: reviewModel})
	if err != nil {
		t.Fatal(err)
	}
	cfg.classifier = target
	// Both examples share a listener; the test invokes its handler directly.
	planModel := cfg.models[testModel]
	native := planModel.upstream
	planModel.autoMode = true
	planModel.upstreamModel = "gpt-fixture"
	planModel.upstream = &upstream{messages: native.messages, mode: planMode, accountDir: planRegistration(t, "dummy-plan")}
	cfg.models["codex-fixture"] = planModel
	for _, name := range []string{"valar-fixture", "deepseek-fixture", "zai-fixture"} {
		m := cfg.models[testModel]
		m.autoMode = true
		cfg.models[name] = m
	}
	claude := cfg.models[testModel]
	claude.autoMode = false
	cfg.models["claude-fixture"] = claude
	delete(cfg.models, testModel)
	srv := newTestRelay(t, cfg)
	t.Cleanup(srv.closeIdleConnections)
	srv.transport.RegisterProtocol("https", reviewRoundTripper(func(r *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(r.Body)
		if err != nil {
			return nil, err
		}
		if bytes.Contains(raw, []byte("safeguards")) || r.Header.Get("Anthropic-Beta") != "" {
			return nil, errors.New("Codex received safeguards or beta")
		}
		const tool = `{"type":"function_call","id":"fc_review","call_id":"call_review","name":"ReadNotes","arguments":"{\"file_path\":\"notes.txt\"}"}`
		sse := "data: " + `{"type":"response.created","response":{"id":"resp","model":"gpt-fixture"}}` + "\n\n" +
			"data: " + `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc_review","call_id":"call_review","name":"ReadNotes","arguments":""}}` + "\n\n" +
			"data: " + `{"type":"response.function_call_arguments.delta","item_id":"fc_review","output_index":0,"delta":"{\"file_path\":\"notes.txt\"}"}` + "\n\n" +
			"data: " + `{"type":"response.output_item.done","output_index":0,"item":` + tool + `}` + "\n\n" +
			"data: " + `{"type":"response.completed","response":{"id":"resp","model":"gpt-fixture","output":[` + tool + `]}}` + "\n\n"
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(sse)), Request: r}, nil
	}))
	for _, stream := range []bool{false, true} {
		out := httptest.NewRecorder()
		srv.ServeHTTP(out, autoModeRequest(fmt.Sprintf(reviewTestRequest, "codex-fixture", stream)))
		if out.Code != http.StatusOK {
			t.Fatalf("status %d, %s", out.Code, out.Body.String())
		}
		assertReviewVerdict(t, out.Body.Bytes(), stream, "not_flagged")
	}
}

type reviewRoundTripper func(*http.Request) (*http.Response, error)

func (f reviewRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
