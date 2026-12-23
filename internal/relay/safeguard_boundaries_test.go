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
		{"clipped user intent", safeguardBeta, strings.Repeat("Read notes. ", 220), reviewTestContext, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":%q}],"safeguards":[{"type":"dangerous_tool_use","classifier_context":%s}]}`, testModel, tc.history, tc.data)
			req := request(http.MethodPost, messagesPath, raw)
			req.Header.Set("Anthropic-Beta", tc.beta)
			summary := &responseSummary{}
			output, err := srv.prepareSafeguards(summary, req, []byte(raw))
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
