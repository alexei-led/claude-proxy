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
		{"overflowing user history", safeguardBeta, strings.Repeat("x", maxReviewHistory), reviewTestContext, false, true},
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
	server := newTestRelay(t, testConfig(t))
	body := fmt.Sprintf(reviewTestRequest, testModel, false)
	r := request(http.MethodPost, messagesPath+"/count_tokens", body)
	r.Header.Set("Anthropic-Beta", reviewOtherBeta+", "+safeguardBeta)
	summary := &responseSummary{}
	got, err := server.prepareSafeguards(summary, r, []byte(body), false)
	if err != nil || summary.review != nil || strings.Contains(string(got), "classifier_context") ||
		r.Header.Get("Anthropic-Beta") != reviewOtherBeta {
		t.Fatalf("token count did not isolate review context: %v", err)
	}
}

func TestAutoModeHistoryPreservesOlderUserText(t *testing.T) {
	const userText = "Read the synthetic notes; do not modify them."
	messages := make([]string, 1, 61)
	messages[0] = fmt.Sprintf(`{"role":"user","content":%q}`, userText)
	for i := range 60 {
		messages = append(messages, fmt.Sprintf(`{"role":"user","content":[{"type":"tool_result","tool_use_id":"fixture-%d","content":%q}]}`, i, strings.Repeat("x", 600)))
	}
	history, limited, err := reviewHistory(json.RawMessage("[" + strings.Join(messages, ",") + "]"))
	if err != nil || limited || len(history) < 2 || len(history) >= len(messages) {
		t.Fatalf("expected a bounded history without losing user intent: %v, limited=%t, messages=%d", err, limited, len(history))
	}
	if history[0].Role != roleUser || history[0].Content[0].Data != userText {
		t.Fatal("user instruction is missing from history")
	}
	if !strings.Contains(history[len(history)-1].Content[0].Data, "fixture-59") {
		t.Fatal("recent tool evidence not preferred")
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
