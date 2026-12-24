package relay

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
)

func TestAutoModeRequestReviewBoundary(t *testing.T) {
	cfg := testConfig(t)
	review := reviewMustNotClassify(t)
	cfg.classifier = review.target
	srv := newTestRelay(t, cfg)
	t.Cleanup(srv.closeIdleConnections)
	const rawContext = `{"v":1,"notes":%q}`
	const userText = "Read notes"
	for _, tc := range []struct {
		name            string
		beta            string
		history, data   string
		reject, limited bool
	}{
		{"missing beta", "", userText, reviewTestContext, true, false},
		{"unknown beta", "dangerous-tool-use-2099-01-01", userText, reviewTestContext, true, false},
		{"full evidence", safeguardBeta, userText, reviewTestContext, false, false},
		{"large environment", safeguardBeta, userText, fmt.Sprintf(rawContext, strings.Repeat("x", maxReviewContext)), false, true},
		{"long user block", safeguardBeta, strings.Repeat("Read notes. ", 350), reviewTestContext, false, false},
		{"overflowing user history", safeguardBeta, strings.Repeat("x", maxReviewIntent), reviewTestContext, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":%s}]}`, testModel, tc.history, tc.data)
			req := request(http.MethodPost, messagesPath, raw)
			req.Header.Set("Anthropic-Beta", tc.beta)
			summary := &responseSummary{}
			output, err := srv.prepareSafeguards(summary, req, []byte(raw), true)
			if tc.reject {
				if !errors.Is(err, errSafeguardProtocol) || output != nil {
					t.Fatal("forwarded a review request without a supported beta")
				}
				return
			}
			if err != nil || summary.review == nil || strings.Contains(string(output), "safeguards") {
				t.Fatalf("did not isolate review context: %v", err)
			}
			if summary.review.limited != tc.limited {
				t.Fatalf("limited=%t, want %t", summary.review.limited, tc.limited)
			}
			if tc.limited {
				calls := []reviewCall{{ID: "synthetic", Name: reviewTestTool, Input: json.RawMessage(reviewTestInput)}}
				v := summary.review.results(t.Context(), calls)[0].Status.ToolUses["synthetic"]
				if v.Type != reviewStatusUnavailable || summary.review.failure != reviewContextLimit {
					t.Fatal("limited context did not fail closed")
				}
			}
		})
	}
}

func TestAutoModeTokenCountDoesNotForwardReview(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || strings.Contains(string(body), "classifier_context") ||
			r.Header.Get("Anthropic-Beta") != reviewOtherBeta {
			t.Errorf("token count did not isolate review context: %v", err)
		}
		_, _ = io.WriteString(w, `{"input_tokens":1}`)
	}))
	defer upstream.Close()
	cfg := testConfig(t)
	configureUpstream(t, cfg, upstream.URL, authBearer, true)
	cfg.classifier = reviewMustNotClassify(t).target
	m := cfg.models[testModel]
	m.autoMode = true
	cfg.models[testModel] = m
	server := newTestRelay(t, cfg)
	t.Cleanup(server.closeIdleConnections)
	r := autoModeRequest(fmt.Sprintf(reviewTestRequest, testModel, false))
	r.URL.Path = countTokensPath
	out := httptest.NewRecorder()
	server.ServeHTTP(out, r)
	if out.Code != http.StatusOK {
		t.Fatalf("token count failed with %d", out.Code)
	}
}

func TestAutoModeOverflowingAssistantHistoryStaysUnavailable(t *testing.T) {
	const userText = "Read the synthetic notes; do not modify them."
	messages := make([]string, 1, 61)
	messages[0] = fmt.Sprintf(`{"role":"user","content":%q}`, userText)
	for i := range 60 {
		messages = append(messages, fmt.Sprintf(`{"role":"assistant","content":[{"type":"tool_use","id":"fixture-%d","name":"ReadNotes","input":{"data":%q}}]}`, i, strings.Repeat("x", 600)))
	}
	history, limited, err := reviewHistory(json.RawMessage("["+strings.Join(messages, ",")+"]"), "")
	if err != nil || !limited || len(history) < 2 || len(history) >= len(messages) {
		t.Fatalf("expected unavailable for over-budget assistant history: %v, limited=%t, messages=%d", err, limited, len(history))
	}
	if history[0].Role != roleUser || history[0].Content[0].Data != userText {
		t.Fatal("user instruction is missing from history")
	}
	if !strings.Contains(history[len(history)-1].Content[0].Data, "fixture-59") {
		t.Fatal("recent tool evidence not preferred")
	}
}

func TestAutoModeToolResultFeedbackIsProtected(t *testing.T) {
	feedback := strings.Repeat("review ", 120) + "Keep the appendix unchanged."
	input := strings.Repeat("details ", 150) + "appendix"
	call := fmt.Sprintf(`{"role":"assistant","content":[{"type":"tool_use","id":"call_review","name":"ReadNotes","input":{"memo":%q}}]}`, input)
	result := fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_review","is_error":true,"content":%q}]}`, feedback)
	// Fill most of the separate assistant budget without spending the
	// capacity reserved for feedback and its referenced call.
	trailing := strings.Repeat(`,{"role":"assistant","content":"`+strings.Repeat("x", 2000)+`"}`, 11)
	history, limited, err := reviewHistory(json.RawMessage("["+call+","+result+trailing+"]"), "")
	if err != nil || limited || len(history) < 2 ||
		!strings.Contains(history[0].Content[0].Data, input) ||
		!strings.Contains(history[1].Content[0].Data, feedback) ||
		!strings.Contains(history[1].Content[0].Data, "is_error=true") {
		t.Fatal("linked call or user feedback was lost")
	}
	for _, raw := range []string{
		"[" + result + "]",
		"[" + call + "," + call + "," + result + "]",
		"[" + call + "," + result + "," + result + "]",
		"[" + result + "," + call + "]",
		"[" + call + "," + strings.Replace(result, feedback, strings.Repeat("x", maxReviewIntent), 1) + "]",
	} {
		if _, limited, err := reviewHistory(json.RawMessage(raw), ""); err != nil || !limited {
			t.Fatal("ambiguous or oversized history must fail closed")
		}
	}
}

func TestAutoModeResultContentMustBeReadable(t *testing.T) {
	const prefix = `[{"role":"assistant","content":[{"type":"tool_use","id":"call_review","name":"ReadNotes","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"call_review","content":`
	for _, tc := range []struct {
		data    string
		limited bool
	}{
		{`"text result"`, false},
		{`[{"type":"text","text":"note"},{"type":"tool_reference","tool_name":"ReadNotes"}]`, false},
		{`[{"type":"text","text":"note"},{"type":"image"}]`, true},
		{`[{"type":"document"}]`, true},
		{`[{"type":"other"}]`, true},
	} {
		_, got, err := reviewHistory(json.RawMessage(prefix+tc.data+" }]}]"), "")
		if err != nil || got != tc.limited {
			t.Fatalf("limited=%t, want %t (%v)", got, tc.limited, err)
		}
	}
}

func TestAutoModeHistoryKeepsSystemRestrictions(t *testing.T) {
	first := strings.Repeat("Read fixture notes. ", 1500)
	const followup = "The user added a restriction: leave the appendix unchanged."
	raw := fmt.Sprintf(`[{"role":"user","content":%q},{"role":"assistant","content":[{"type":"text","text":"Reading"}]},{"role":"system","content":[{"type":"text","text":%q}]}]`, first, followup)
	history, limited, err := reviewHistory(json.RawMessage(raw), "")
	if err != nil || limited || len(history) != 3 || history[0].Content[0].Data != first ||
		history[2].Role != reviewSystemRole || history[2].Content[0].Data != followup {
		t.Fatal("history lost a long prompt or mid-conversation restriction")
	}
}

func TestAutoModeHistoryPreservesAssistantQuestion(t *testing.T) {
	question := strings.Repeat("Review complete. ", 160) + "Should I update the appendix?"
	raw := fmt.Sprintf(`[{"role":"assistant","content":%q},{"role":"user","content":"No, leave it unchanged."}]`, question)
	history, limited, err := reviewHistory(json.RawMessage(raw), "")
	if err != nil || limited || len(history) != 2 || history[0].Content[0].Data != question {
		t.Fatal("assistant question lost the context of the user reply")
	}
}

func TestAutoModePlanReviewPreservesReplayableCommentary(t *testing.T) {
	const prefix = planScopedPrefix + "same:"
	const note = "Should I update the appendix?"
	tmpl := `{"messages":[{"role":"assistant","content":[{"type":"thinking","thinking":%q,"signature":%q},{"type":"thinking","thinking":"private","signature":%q}]},{"role":"user","content":"No, leave it unchanged."}]}`
	body := []byte(fmt.Sprintf(tmpl, note, prefix+codexCommentaryMarker, prefix+"opaque"))

	review := &safeguardReview{context: json.RawMessage(reviewTestContext)}
	if err := review.refreshPlanHistory(body, prefix); err != nil || review.limited {
		t.Fatalf("review history unavailable: %v", err)
	}
	if len(review.history) != 2 || len(review.history[0].Content) != 1 ||
		review.history[0].Content[0] != (reviewBlock{Type: reviewTextBlock, Data: note}) {
		t.Fatal("review lost dialogue or retained private thinking")
	}

	for _, other := range []string{"", planScopedPrefix + "other:"} {
		if err := review.refreshPlanHistory(body, other); err != nil || !review.limited ||
			len(review.history) != 1 || review.history[0].Role != roleUser {
			t.Fatalf("omitted commentary did not fail closed: %v", err)
		}
	}
}

func TestAutoModeHistoryUnsupportedInputStaysUnavailable(t *testing.T) {
	for _, raw := range []string{
		`[{"role":"user","content":[{"type":"image"}]}]`,
		`[{"role":"system","content":[{"type":"document"}]}]`,
		`[{"role":"unknown","content":"unrecognized"}]`,
		`[{"role":"assistant","content":[{"type":"tool_result","tool_use_id":"call_review","content":"unsupported placement"}]}]`,
		`[{"role":"assistant","content":[{"type":"tool_use","id":"call_review","name":"ReadNotes","input":{}}]},{"role":"system","content":[{"type":"tool_result","tool_use_id":"call_review","content":"unsupported placement"}]}]`,
	} {
		if _, limited, err := reviewHistory(json.RawMessage(raw), ""); err != nil || !limited {
			t.Fatalf("unsupported input must not permit a decision: %v", err)
		}
	}
}

func TestAutoModeReviewRequiresOKResponse(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", mediaJSON)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, reviewTestMessage)
	}))
	defer upstream.Close()
	cfg := testConfig(t)
	configureUpstream(t, cfg, upstream.URL, authBearer, false)
	cfg.classifier = reviewMustNotClassify(t).target
	m := cfg.models[testModel]
	m.autoMode = true
	cfg.models[testModel] = m
	server := newTestRelay(t, cfg)
	t.Cleanup(server.closeIdleConnections)
	out := httptest.NewRecorder()
	server.ServeHTTP(out, autoModeRequest(fmt.Sprintf(reviewTestRequest, testModel, false)))
	if out.Code != http.StatusBadGateway {
		t.Fatalf("got %d, want %d", out.Code, http.StatusBadGateway)
	}
}

func TestAutoModeSSEEventSyntax(t *testing.T) {
	for _, frame := range []string{
		"data: {\"type\":\"ping\"}\n\n",
		"event: ping\ndata: {\r\"type\":\"ping\"}\n\n",
		"\ufeffevent: ping\ndata: {\"type\":\"ping\"}\n\n",
	} {
		review := (&safeguardReview{}).stream()
		if _, err := review.chunk(t.Context(), []byte(frame)); !errors.Is(err, errSafeguardProtocol) {
			t.Fatal("accepted non-canonical SSE syntax")
		}
	}
}

func TestAutoModeStreamAllowsProviderSideToolResults(t *testing.T) {
	base := strings.ReplaceAll(reviewedTestStream(false), "\r\n", "\n")
	data := strings.Replace(base, `"type":"tool_use","id":`, `"type":"server_tool_use","id":`, 1)
	data = strings.Replace(data, `"stop_reason":"tool_use"`, `"stop_reason":"end_turn"`, 1)
	review := reviewMustNotClassify(t)
	output, err := review.stream().chunk(t.Context(), []byte(data))
	if err != nil || !strings.Contains(string(output), `"tool_uses":{}`) {
		t.Fatalf("provider-side tool was treated as a client action: %v", err)
	}
}

func TestAutoModeEmptyInputDelta(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = io.WriteString(w, classifierTestReply(`{"call_review":"not_flagged"}`))
	}))
	defer server.Close()
	target, err := compileClassifier("", &classifierConfig{URL: server.URL + "/v1/chat/completions", Model: reviewModel})
	if err != nil {
		t.Fatal(err)
	}
	review := &safeguardReview{target: target, transport: server.Client().Transport, context: json.RawMessage(reviewTestContext)}
	sse := strings.ReplaceAll(reviewedTestStream(false), "\r\n", "\n")
	start := strings.Index(sse, "event: content_block_delta")
	stop := strings.Index(sse, "event: content_block_stop")
	sse = sse[:start] + "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"\"}}\n\n" + sse[stop:]
	out, err := review.stream().chunk(t.Context(), []byte(sse))
	if err != nil {
		t.Fatal(err)
	}
	assertReviewVerdict(t, out, true, decisionSafe)
	if hits.Load() != 1 {
		t.Fatal("empty tool input did not cause one review")
	}
}

func TestAutoModeClassifierKeyRotation(t *testing.T) {
	key := writeFixture(t, "rotating-classifier-key", reviewTestKey, 0o600)
	path := configFixture(t, func(s string) string {
		field := fmt.Sprintf(`"auto_mode_classifier":{"url":"http://127.0.0.1:8080/v1/systemone","model":%q,"api":"system-one","key_file":%q},`, reviewModel, key)
		return strings.Replace(s, versionFragment, field+versionFragment, 1)
	})
	before, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(key, []byte("rotated-fixture-key"), 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if before.fingerprint == after.fingerprint {
		t.Fatal("classifier key rotation reused the old snapshot identity")
	}
}
