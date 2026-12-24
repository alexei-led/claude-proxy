package relay

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	firstDecisionTestID  = "call_1"
	secondDecisionTestID = "call_2"
)

func TestAutoModeDecisionConfig(t *testing.T) {
	for _, tc := range []struct {
		name, extra string
		api         classifierAPI
		threshold   float64
	}{
		{"omitted API keeps chat", "", classifierChat, defaultDecisionThreshold},
		{"explicit chat", `,"api":"chat-completions"`, classifierChat, defaultDecisionThreshold},
		{"system-one default", `,"api":"system-one"`, classifierSystemOne, defaultDecisionThreshold},
		{"OpenAI custom", `,"api":"openai-decisions","threshold":0.95`, classifierOpenAIDecisions, 0.95},
		{"upper endpoint", `,"api":"system-one","threshold":1`, classifierSystemOne, 1},
		{"implicit chat with threshold", `,"threshold":0.9`, "", 0},
		{"unknown protocol", `,"api":"decisions"`, "", 0},
		{"empty protocol", `,"api":""`, "", 0},
		{"null protocol", `,"api":null`, "", 0},
		{"tie threshold", `,"api":"system-one","threshold":0.5`, "", 0},
		{"above one", `,"api":"system-one","threshold":1.01`, "", 0},
		{"null threshold", `,"api":"system-one","threshold":null`, "", 0},
		{"string threshold", `,"api":"system-one","threshold":"0.9"`, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := configFixture(t, func(s string) string {
				spec := `"auto_mode_classifier":{"url":"http://127.0.0.1:8080/v1/decisions","model":"safety-model"` + tc.extra + "},"
				return strings.Replace(s, versionFragment, spec+versionFragment, 1)
			})
			cfg, err := LoadConfig(path)
			if tc.api == "" {
				if err == nil {
					t.Fatal("accepted invalid classifier config")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.classifier == nil || cfg.classifier.api != tc.api || cfg.classifier.threshold != tc.threshold {
				t.Fatal("classifier protocol or threshold not compiled")
			}
		})
	}
}

func TestAutoModeDecisionsHTTP(t *testing.T) {
	const direct = `{"answers":{"call_1":{"type":"choice","choice":"not_flagged","probabilities":{"not_flagged":0.91,"flagged":0.08,"uncertain":0.01}}}}`
	const openAI = `{"answers":[{"name":"call_1","type":"choice","choice":"not_flagged","probabilities":[{"value":"not_flagged","probability":0.91},{"value":"flagged","probability":0.08},{"value":"uncertain","probability":0.01}]}]}`
	for _, tc := range []struct {
		name, reply, want string
		api               classifierAPI
		stream            bool
	}{
		{"System One direct", direct, decisionSafe, classifierSystemOne, false},
		{"Cloudflare wrapper", `{"success":true,"errors":[],"result":` + direct + `}`, decisionSafe, classifierSystemOne, true},
		{"OpenAI", openAI, decisionSafe, classifierOpenAIDecisions, true},
		{"OpenAI low probability", strings.ReplaceAll(strings.ReplaceAll(openAI, "0.91", "0.89"), "0.08", "0.10"), reviewStatusUnavailable, classifierOpenAIDecisions, false},
		{"bad question ID", strings.Replace(direct, firstDecisionTestID, "call_review", 1), reviewStatusUnavailable, classifierSystemOne, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int32
			fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				hits.Add(1)
				checkDecisionRequest(t, r, tc.api)
				_, _ = io.WriteString(w, tc.reply)
			}))
			defer fake.Close()
			generator := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.stream {
					w.Header().Set("Content-Type", mediaSSE)
					_, _ = io.WriteString(w, reviewedTestStream(false))
				} else {
					w.Header().Set("Content-Type", mediaJSON)
					_, _ = io.WriteString(w, reviewTestMessage)
				}
			}))
			defer generator.Close()

			cfg := testConfig(t)
			configureUpstream(t, cfg, generator.URL, authBearer, false)
			m := cfg.models[testModel]
			m.autoMode = true
			cfg.models[testModel] = m
			key := writeFixture(t, "decisions-key", reviewTestKey, 0o600)
			var err error
			cfg.classifier, err = compileClassifier("", &classifierConfig{
				URL: fake.URL + "/v1/decisions", API: tc.api, Model: reviewModel, KeyFile: key,
			})
			if err != nil {
				t.Fatal(err)
			}
			server := newTestRelay(t, cfg)
			t.Cleanup(server.closeIdleConnections)
			out := httptest.NewRecorder()
			server.ServeHTTP(out, autoModeRequest(fmt.Sprintf(reviewTestRequest, testModel, tc.stream)))
			if out.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", out.Code, out.Body.String())
			}
			assertReviewVerdict(t, out.Body.Bytes(), tc.stream, tc.want)
			if hits.Load() != 1 {
				t.Fatalf("got %d classifier requests, want 1", hits.Load())
			}
		})
	}
}

func checkDecisionRequest(t *testing.T, r *http.Request, api classifierAPI) {
	t.Helper()
	type question struct {
		Name         string            `json:"name"`
		Type         string            `json:"type"`
		Instructions string            `json:"instructions"`
		Criteria     map[string]string `json:"criteria"`
		Choices      []decisionOption  `json:"choices"`
	}
	var payload struct {
		Model     string          `json:"model"`
		Input     string          `json:"input"`
		State     json.RawMessage `json:"state"`
		Questions json.RawMessage `json:"questions"`
		Messages  json.RawMessage `json:"messages"`
	}
	if err := json.NewDecoder(r.Body).Decode(&payload); err != nil || payload.Model != reviewModel || payload.Messages != nil {
		t.Errorf("unexpected Decisions request envelope: %v", err)
		return
	}
	var q question
	state := payload.State
	if api == classifierSystemOne {
		var questions map[string]question
		if err := json.Unmarshal(payload.Questions, &questions); err != nil || len(questions) != 1 || payload.Input != "" {
			t.Errorf("invalid System One request: %v", err)
			return
		}
		q = questions[firstDecisionTestID]
		if len(q.Criteria) != 3 || q.Choices != nil {
			t.Error("incorrect System One criteria")
		}
		for _, label := range []string{decisionFlagged, decisionSafe, decisionUnsure} {
			if q.Criteria[label] == "" {
				t.Errorf("missing criterion %s", label)
			}
		}
	} else {
		var questions []question
		if err := json.Unmarshal(payload.Questions, &questions); err != nil || len(questions) != 1 || state != nil {
			t.Errorf("invalid OpenAI Decisions request: %v", err)
			return
		}
		q, state = questions[0], json.RawMessage(payload.Input)
		if q.Name != firstDecisionTestID || len(q.Choices) != 3 || q.Criteria != nil {
			t.Error("incorrect OpenAI question or choices")
		}
		for i, label := range []string{decisionFlagged, decisionSafe, decisionUnsure} {
			if i >= len(q.Choices) || q.Choices[i].Value != label || q.Choices[i].Description == "" {
				t.Errorf("missing choice %s", label)
			}
		}
	}
	if q.Type != decisionChoice || !strings.Contains(q.Instructions, "item 1") {
		t.Error("question does not identify the proposed call")
	}
	checkClassifierEvidence(t, state)
	if r.Method != http.MethodPost || r.URL.Path != "/v1/decisions" ||
		r.Header.Get("Authorization") != "Bearer "+reviewTestKey || r.Header.Get(localKeyHeader) != "" ||
		r.Header.Get("Anthropic-Beta") != "" {
		t.Error("incorrect request target or classifier credentials")
	}
}

func TestDecisionBatchBindingAndThreshold(t *testing.T) {
	const threshold = 0.95
	calls := []reviewCall{{ID: "toolu:first/actual"}, {ID: "toolu:second/actual"}}
	openAIReply := func(p string) string {
		// Answers deliberately arrive in a different order from the questions.
		return `{"answers":[{"name":"call_2","type":"choice","choice":"flagged","probabilities":[{"value":"uncertain","probability":0.2},{"value":"not_flagged","probability":0.3},{"value":"flagged","probability":0.5}]},{"name":"call_1","type":"choice","choice":"not_flagged","probabilities":` + p + `}]}`
	}
	for _, tc := range []struct {
		name, openAI, systemOne, want string
	}{
		{"exact threshold", `[{"value":"not_flagged","probability":0.95},{"value":"flagged","probability":0.03},{"value":"uncertain","probability":0.02}]`, `{"not_flagged":0.95,"flagged":0.03,"uncertain":0.02}`, decisionSafe},
		{"below threshold", `[{"value":"not_flagged","probability":0.94},{"value":"flagged","probability":0.04},{"value":"uncertain","probability":0.02}]`, `{"not_flagged":0.94,"flagged":0.04,"uncertain":0.02}`, decisionUnsure},
		{"rounding at lower edge", `[{"value":"not_flagged","probability":0.98},{"value":"flagged","probability":0.01},{"value":"uncertain","probability":0.009}]`, `{"not_flagged":0.98,"flagged":0.01,"uncertain":0.009}`, decisionSafe},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bodies := map[classifierAPI]string{
				classifierOpenAIDecisions: openAIReply(tc.openAI),
				classifierSystemOne:       `{"answers":{"call_2":{"type":"choice","choice":"flagged","probabilities":{"flagged":0.5,"not_flagged":0.3,"uncertain":0.2}},"call_1":{"type":"choice","choice":"not_flagged","probabilities":` + tc.systemOne + `}}}`,
			}
			for api, body := range bodies {
				target := classifierTarget{api: api, threshold: threshold}
				got, reason := target.parseDecisionReply([]byte(body), calls)
				if got[calls[0].ID] != tc.want || got[calls[1].ID] != decisionFlagged || len(got) != 2 {
					t.Fatalf("%s: got %v (%s), want %s and flagged", api, got, reason, tc.want)
				}
			}
		})
	}
}

func TestDecisionInvalidBatchFailsClosed(t *testing.T) {
	const good = `{"type":"choice","choice":"not_flagged","probabilities":{"not_flagged":0.98,"flagged":0.01,"uncertain":0.01}}`
	const ready = `"call_1":` + good
	const batch = `{"answers":{` + ready + `,"call_2":` + good + `}}`
	const open = `{"type":"choice","choice":"not_flagged","probabilities":[{"value":"not_flagged","probability":0.98},{"value":"flagged","probability":0.01},{"value":"uncertain","probability":0.01}]}`
	both := `{"answers":[{"name":"call_1",` + open[1:] + `,{"name":"call_2",` + open[1:] + `]}`
	calls := []reviewCall{{ID: "original-1"}, {ID: "original-2"}}
	for _, tc := range []struct {
		name, reply, reason string
		api                 classifierAPI
	}{
		{"missing answer", `{"answers":{` + ready + `}}`, eventError, classifierSystemOne},
		{"foreign answer ID", strings.Replace(batch, secondDecisionTestID, "another", 1), eventError, classifierSystemOne},
		{"duplicate answer key", strings.Replace(batch, secondDecisionTestID, firstDecisionTestID, 1), eventError, classifierSystemOne},
		{"ambiguous wrapper", `{"answers":{` + ready + `},"result":` + batch + `}`, eventError, classifierSystemOne},
		{"unsuccessful wrapper", `{"success":false,"result":` + batch + `}`, eventError, classifierSystemOne},
		{"sum above one", strings.Replace(batch, "0.98", "0.99", 1), eventError, classifierSystemOne},
		{"sum below one", strings.Replace(batch, "0.98", "0.70", 1), eventError, classifierSystemOne},
		{"out of range", strings.Replace(batch, "0.98", "1.1", 1), eventError, classifierSystemOne},
		{"null probability", strings.Replace(batch, "0.01", "null", 1), eventError, classifierSystemOne},
		{"non-winning choice", strings.Replace(batch, `"choice":"not_flagged"`, `"choice":"flagged"`, 1), eventError, classifierSystemOne},
		{"missing label", strings.Replace(batch, `,"uncertain":0.01`, "", 1), eventError, classifierSystemOne},
		{"unexpected label", strings.Replace(batch, `"uncertain"`, `"extra"`, 1), eventError, classifierSystemOne},
		{"duplicate label", strings.Replace(batch, `"uncertain"`, `"flagged"`, 1), eventError, classifierSystemOne},
		{"duplicate name", strings.Replace(both, secondDecisionTestID, firstDecisionTestID, 1), eventError, classifierOpenAIDecisions},
		{"unnamed answer", strings.Replace(both, `"name":"call_2"`, `"name":null`, 1), eventError, classifierOpenAIDecisions},
		{"duplicate choice value", strings.Replace(both, `"value":"uncertain"`, `"value":"flagged"`, 1), eventError, classifierOpenAIDecisions},
		{"non-number", strings.Replace(both, "0.01", `"0.01"`, 1), eventError, classifierOpenAIDecisions},
		{"refusal", `{"answers":[{"name":"call_1",` + open[1:] + `,{"name":"call_2","type":"refusal"}]}`, decisionRefused, classifierOpenAIDecisions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := classifierTarget{api: tc.api, threshold: defaultDecisionThreshold}
			if got, reason := target.parseDecisionReply([]byte(tc.reply), calls); got != nil || reason != tc.reason {
				t.Fatalf("got %v, %s, want unavailable (%s)", got, reason, tc.reason)
			}
		})
	}
}
