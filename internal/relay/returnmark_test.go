package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	markOpus     = "claude-opus-5-5"
	markSonnet   = "claude-sonnet-5-5"
	markMetadata = `{"user_id":"{\"session_id\":\"mark-session\"}"}`
	markLong     = `{"type":"ephemeral","ttl":"1h"}`
)

// markBody builds a Claude Code style request with steps tool loops. Like
// Claude Code, it marks the system prompt and the newest block.
func markBody(model string, steps int, final string) []byte {
	messages := make([]string, 1, 1+2*steps)
	messages[0] = `{"role":"user","content":[{"type":"text","text":"task"}]}`
	for i := range steps {
		id := "toolu_" + strconv.Itoa(i)
		messages = append(messages,
			`{"role":"assistant","content":[{"type":"thinking","thinking":"t","signature":"s`+strconv.Itoa(i)+`"},{"type":"tool_use","id":"`+id+`","name":"Read","input":{}}]}`,
			`{"role":"user","content":[{"type":"tool_result","tool_use_id":"`+id+`","content":"r`+strconv.Itoa(i)+`"}]}`)
	}
	last := messages[len(messages)-1]
	messages[len(messages)-1] = strings.TrimSuffix(last, "}]}") + `,"cache_control":` + final + `}]}`
	return []byte(`{"model":"` + model + `","max_tokens":100,"metadata":` + markMetadata +
		`,"system":[{"type":"text","text":"system","cache_control":{"type":"ephemeral","ttl":"1h"}}],"messages":[` + strings.Join(messages, ",") + `]}`)
}

func markControls(t *testing.T, body []byte) map[[2]int]string {
	t.Helper()
	var request struct {
		Messages []struct {
			Content []struct {
				CacheControl json.RawMessage `json:"cache_control"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &request); err != nil {
		t.Fatalf("invalid body: %v\n%s", err, body)
	}
	controls := map[[2]int]string{}
	for i, message := range request.Messages {
		for j, block := range message.Content {
			if block.CacheControl != nil {
				controls[[2]int{i, j}] = string(block.CacheControl)
			}
		}
	}
	return controls
}

func TestReturnMark(t *testing.T) {
	marks := newReturnMarks()
	clock := time.Unix(1_800_000_000, 0)
	marks.now = func() time.Time { return clock }
	main := http.Header{}
	send := func(t *testing.T, body []byte, model string, commit bool) ([]byte, *pendingMark) {
		t.Helper()
		clock = clock.Add(10 * time.Second)
		var routing struct {
			Metadata json.RawMessage `json:"metadata"`
		}
		_ = json.Unmarshal(body, &routing)
		out, pending := marks.mark(body, model, routing.Metadata, main)
		if commit && pending != nil {
			marks.commit(pending)
		}
		return out, pending
	}

	first := markBody(markOpus, 2, markLong)
	if out, pending := send(t, first, markOpus, true); !bytes.Equal(out, first) || pending == nil || pending.added ||
		pending.point == nil || pending.point.message != 4 || pending.point.block != 0 || pending.point.ttl != ttlLong {
		t.Fatalf("first request: pending=%+v", pending)
	}
	for steps := 3; steps <= 12; steps++ {
		if out, pending := send(t, markBody(markSonnet, steps, markLong), markSonnet, true); pending.added || !bytes.Equal(out, markBody(markSonnet, steps, markLong)) {
			t.Fatal("a first request on a model must not be marked")
		}
	}

	back := markBody(markOpus, 13, markLong)
	t.Run("failed return keeps the state", func(t *testing.T) {
		if _, pending := send(t, back, markOpus, false); !pending.added {
			t.Fatal("return was not marked")
		}
	})
	out, pending := send(t, back, markOpus, true)
	if !pending.added {
		t.Fatal("return to the earlier model was not marked")
	}
	controls := markControls(t, out)
	if len(controls) != 2 || controls[[2]int{4, 0}] != markLong || controls[[2]int{26, 0}] != markLong {
		t.Fatalf("breakpoints after the mark: %v", controls)
	}
	head, tail, _ := bytes.Cut(out, []byte(`"messages":`))
	if !bytes.Equal(append(append(head, `"messages":`...), bytes.Replace(tail, []byte(`,"cache_control":`+markLong+`}`), []byte("}"), 1)...), back) {
		t.Fatal("the mark changed other request bytes")
	}
	if out, pending := send(t, markBody(markOpus, 14, markLong), markOpus, true); pending.added || len(markControls(t, out)) != 1 {
		t.Fatal("a continuation on the same model must not be marked")
	}
}

func TestReturnMarkShortTTL(t *testing.T) {
	const short = `{"type":"ephemeral"}`
	marks := newReturnMarks()
	clock := time.Unix(1_800_000_000, 0)
	marks.now = func() time.Time { return clock }
	for _, step := range []struct {
		model string
		steps int
	}{{markOpus, 2}, {markSonnet, 9}} {
		_, pending := marks.mark(markBody(step.model, step.steps, short), step.model, json.RawMessage(markMetadata), http.Header{})
		marks.commit(pending)
	}
	clock = clock.Add(4 * time.Minute)
	out, pending := marks.mark(markBody(markOpus, 10, short), markOpus, json.RawMessage(markMetadata), http.Header{})
	if !pending.added || markControls(t, out)[[2]int{4, 0}] != short {
		t.Fatalf("5-minute entry was not marked with its own TTL: %v", markControls(t, out))
	}
	clock = clock.Add(time.Minute)
	if _, pending = marks.mark(markBody(markOpus, 10, short), markOpus, json.RawMessage(markMetadata), http.Header{}); pending.added {
		t.Fatal("expired 5-minute entry was marked")
	}
}

func TestReturnMarkSkips(t *testing.T) {
	setup := func(t *testing.T) (*returnMarks, *time.Time) {
		t.Helper()
		marks := newReturnMarks()
		clock := time.Unix(1_800_000_000, 0)
		marks.now = func() time.Time { return clock }
		_, pending := marks.mark(markBody(markOpus, 2, markLong), markOpus, json.RawMessage(markMetadata), http.Header{})
		marks.commit(pending)
		_, pending = marks.mark(markBody(markSonnet, 10, markLong), markSonnet, json.RawMessage(markMetadata), http.Header{})
		marks.commit(pending)
		return marks, &clock
	}
	for _, tc := range []struct {
		name     string
		body     []byte
		model    string
		metadata string
		header   http.Header
		advance  time.Duration
	}{
		{"subagent", markBody(markOpus, 11, markLong), markOpus, markMetadata, http.Header{agentIDHeader: {"a1"}}, 0},
		{"no session", markBody(markOpus, 11, markLong), markOpus, `{"user_id":"opaque"}`, nil, 0},
		{"other session", markBody(markOpus, 11, markLong), markOpus, strings.Replace(markMetadata, "mark-session", "other", 1), nil, 0},
		{"not a Claude model", markBody("deepseek-flash", 11, markLong), "deepseek-flash", markMetadata, nil, 0},
		{"entry expired", markBody(markOpus, 11, markLong), markOpus, markMetadata, nil, ttlLong},
		{"history changed", bytes.Replace(markBody(markOpus, 11, markLong), []byte(`"r1"`), []byte(`"edited"`), 1), markOpus, markMetadata, nil, 0},
		{"history rewound", markBody(markOpus, 1, markLong), markOpus, markMetadata, nil, 0},
		{"an earlier shorter TTL", bytes.Replace(markBody(markOpus, 11, markLong), []byte(`"system","cache_control":`+markLong), []byte(`"system","cache_control":{"type":"ephemeral"}`), 1), markOpus, markMetadata, nil, 0},
		{"no free breakpoint", bytes.Replace(markBody(markOpus, 11, markLong), []byte(`"r5"`), []byte(`"r5","cache_control":{"type":"ephemeral","ttl":"1h"}},{"type":"text","text":"a","cache_control":{"type":"ephemeral","ttl":"1h"}`), 1), markOpus, markMetadata, nil, 0},
		{"breakpoint inside tool result content", bytes.Replace(markBody(markOpus, 11, markLong), []byte(`"content":"r5"`), []byte(`"content":[{"type":"text","text":"r5","cache_control":{"type":"ephemeral"}}]`), 1), markOpus, markMetadata, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marks, clock := setup(t)
			*clock = clock.Add(tc.advance)
			if tc.header == nil {
				tc.header = http.Header{}
			}
			out, pending := marks.mark(tc.body, tc.model, json.RawMessage(tc.metadata), tc.header)
			if (pending != nil && pending.added) || !bytes.Equal(out, tc.body) {
				t.Fatal("request was marked")
			}
		})
	}
}

func TestReturnMarkSessionsAreBounded(t *testing.T) {
	marks := newReturnMarks()
	for i := range markSessions + 5 {
		marks.commit(&pendingMark{session: "s" + strconv.Itoa(i), model: markOpus})
	}
	if len(marks.sessions) != markSessions {
		t.Fatalf("sessions = %d", len(marks.sessions))
	}
}

// TestReturnMarkRoute sends a model switch and a return through a native
// OAuth route and checks the upstream body and the request record.
func TestReturnMarkRoute(t *testing.T) {
	bodies := make(chan []byte, 8)
	status := http.StatusOK
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"type":"message","model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(fake.Close)
	target, err := url.Parse(fake.URL + "/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	config := testConfig(t)
	route := &upstream{messages: target, mode: authOAuth}
	for _, id := range []string{markOpus, markSonnet} {
		config.models[id] = model{upstream: route, label: "anthropic"}
	}
	var logs bytes.Buffer
	server := NewServer(config, slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(server.transport.CloseIdleConnections)
	send := func(t *testing.T, body []byte) []byte {
		t.Helper()
		recorder := httptest.NewRecorder()
		server.ServeHTTP(recorder, request(http.MethodPost, messagesPath, string(body)))
		if recorder.Code != status {
			t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
		}
		return <-bodies
	}
	if sent := send(t, markBody(markOpus, 2, markLong)); !bytes.Equal(sent, markBody(markOpus, 2, markLong)) {
		t.Fatal("first request was changed")
	}
	status = http.StatusInternalServerError
	send(t, markBody(markSonnet, 9, markLong))
	if sent := send(t, markBody(markOpus, 10, markLong)); !bytes.Equal(sent, markBody(markOpus, 10, markLong)) {
		t.Fatal("a failed request on another model must not count as a switch")
	}
	status = http.StatusOK
	send(t, markBody(markSonnet, 11, markLong))
	sent := send(t, markBody(markOpus, 12, markLong))
	// The failed opus request did not move opus's point.
	if markControls(t, sent)[[2]int{4, 0}] != markLong {
		t.Fatalf("return was not marked at the last opus breakpoint: %v", markControls(t, sent))
	}
	if strings.Count(logs.String(), `"return_mark":true`) != 1 {
		t.Fatalf("want one return_mark record: %s", logs.String())
	}
}

func TestTTLOrder(t *testing.T) {
	system := breakpoint{message: -1, block: -1, ttl: ttlLong}
	for _, tc := range []struct {
		name   string
		points []breakpoint
		target markPoint
		want   bool
	}{
		{"all long", []breakpoint{system, {message: 9, ttl: ttlLong}}, markPoint{message: 4, ttl: ttlLong}, true},
		{"short after long", []breakpoint{system, {message: 9, ttl: ttlShort}}, markPoint{message: 4, ttl: ttlLong}, true},
		{"long after a short mark", []breakpoint{system, {message: 9, ttl: ttlLong}}, markPoint{message: 4, ttl: ttlShort}, false},
		{"short before a long mark", []breakpoint{{message: -1, block: -1, ttl: ttlShort}}, markPoint{message: 4, ttl: ttlLong}, false},
		{"automatic slot after the mark", []breakpoint{system, {message: 12, ttl: ttlShort}}, markPoint{message: 4, ttl: ttlShort}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ttlOrderHolds(tc.points, tc.target); got != tc.want {
				t.Fatalf("ttlOrderHolds = %v", got)
			}
		})
	}
}
