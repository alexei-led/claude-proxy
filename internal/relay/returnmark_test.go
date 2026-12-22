package relay

import (
	"bytes"
	"crypto/sha256"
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
	markGPT      = "gpt-6.2-sol"
	markMetadata = `{"user_id":"{\"session_id\":\"mark-session\"}"}`
	markLong     = `{"type":"ephemeral","ttl":"1h"}`
	markShort    = `{"type":"ephemeral"}`
)

type blockAt = [2]int

// claudeBody builds a request with steps tool loops and breakpoints on the
// given message blocks. Like Claude Code 2.1.348, it also marks system[1] and
// system[2] with the same control.
func claudeBody(model string, steps int, control string, marks ...blockAt) []byte {
	type message struct {
		role   string
		blocks []string
	}
	messages := make([]message, 1, 1+2*steps)
	messages[0] = message{"user", []string{`{"type":"text","text":"task"}`}}
	for i := range steps {
		id, n := "toolu_"+strconv.Itoa(i), strconv.Itoa(i)
		messages = append(messages,
			message{"assistant", []string{`{"type":"thinking","thinking":"t","signature":"s` + n + `"}`, `{"type":"tool_use","id":"` + id + `","name":"Read","input":{}}`}},
			message{"user", []string{`{"type":"tool_result","tool_use_id":"` + id + `","content":"r` + n + `"}`}})
	}
	for _, at := range marks {
		block := &messages[at[0]].blocks[at[1]]
		*block = strings.TrimSuffix(*block, "}") + `,"cache_control":` + control + `}`
	}
	encoded := make([]string, len(messages))
	for i, entry := range messages {
		encoded[i] = `{"role":"` + entry.role + `","content":[` + strings.Join(entry.blocks, ",") + `]}`
	}
	return []byte(`{"model":"` + model + `","max_tokens":100,"metadata":` + markMetadata +
		`,"system":[{"type":"text","text":"billing"},{"type":"text","text":"s1","cache_control":` + control +
		`},{"type":"text","text":"s2","cache_control":` + control + `}],"messages":[` + strings.Join(encoded, ",") + `]}`)
}

// markBody is a Claude Code request: four breakpoints once a tool loop ran,
// on the previous step's tool call and the newest tool result.
func markBody(model string, steps int, control string) []byte {
	if steps == 0 {
		return claudeBody(model, 0, control, blockAt{0, 0})
	}
	last := 2 * steps
	return claudeBody(model, steps, control, blockAt{last - 1, 1}, blockAt{last, 0})
}

func markControls(t *testing.T, body []byte) map[blockAt]string {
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
	controls := map[blockAt]string{}
	for i, message := range request.Messages {
		for j, block := range message.Content {
			if block.CacheControl != nil {
				controls[blockAt{i, j}] = string(block.CacheControl)
			}
		}
	}
	return controls
}

// sendMark runs one request through the relay's return-mark steps.
func sendMark(marks *returnMarks, body []byte, model string, header http.Header) ([]byte, *pendingMark) {
	var routing struct {
		Metadata json.RawMessage `json:"metadata"`
	}
	_ = json.Unmarshal(body, &routing)
	if header == nil {
		header = http.Header{}
	}
	pending := marks.track(model, routing.Metadata, header)
	return marks.apply(body, pending), pending
}

// assertLatestModel checks the model a later return is measured from.
func assertLatestModel(t *testing.T, server *Server, session, model string) {
	t.Helper()
	if state := server.marks.sessions[sha256.Sum256([]byte(session))]; state == nil || state.lastModel != model {
		t.Fatalf("latest main-chain model is not %s", model)
	}
}

func added(pending *pendingMark) bool { return pending != nil && pending.added }

type markStep struct {
	body  []byte
	model string
}

func commitSteps(t *testing.T, marks *returnMarks, steps ...markStep) {
	t.Helper()
	for _, step := range steps {
		_, pending := sendMark(marks, step.body, step.model, nil)
		if pending == nil {
			t.Fatal("main-chain request was not tracked")
		}
		marks.commit(pending)
	}
}

// leaveAndReturn runs opus for 2 steps and sonnet for 10, then sends back.
func leaveAndReturn(t *testing.T, back markStep, header http.Header) ([]byte, *pendingMark) {
	t.Helper()
	marks := newReturnMarks()
	commitSteps(t, marks, markStep{markBody(markOpus, 2, markLong), markOpus}, markStep{markBody(markSonnet, 10, markLong), markSonnet})
	return sendMark(marks, back.body, back.model, header)
}

func TestReturnMark(t *testing.T) {
	marks := newReturnMarks()
	clock := time.Unix(1_800_000_000, 0)
	marks.now = func() time.Time { return clock }
	send := func(t *testing.T, body []byte, model string, commit bool) ([]byte, *pendingMark) {
		t.Helper()
		clock = clock.Add(10 * time.Second)
		out, pending := sendMark(marks, body, model, nil)
		if commit {
			marks.commit(pending)
		}
		return out, pending
	}

	first := markBody(markOpus, 2, markLong)
	if out, pending := send(t, first, markOpus, true); !bytes.Equal(out, first) || added(pending) || len(pending.points) != 2 ||
		pending.points[1].message != 4 || pending.points[1].block != 0 || pending.points[1].ttl != ttlLong {
		t.Fatalf("first request: pending=%+v", pending)
	}
	for steps := 3; steps <= 12; steps++ {
		body := markBody(markSonnet, steps, markLong)
		if out, pending := send(t, body, markSonnet, true); added(pending) || !bytes.Equal(out, body) {
			t.Fatal("a first request on a model must not be marked")
		}
	}

	back := markBody(markOpus, 13, markLong)
	t.Run("failed return keeps the state", func(t *testing.T) {
		if _, pending := send(t, back, markOpus, false); !added(pending) {
			t.Fatal("return was not marked")
		}
	})
	out, pending := send(t, back, markOpus, true)
	if !added(pending) {
		t.Fatal("return to the earlier model was not marked")
	}
	// The mark replaces the previous step's tool call breakpoint; nothing else changes.
	if want := claudeBody(markOpus, 13, markLong, blockAt{4, 0}, blockAt{26, 0}); !bytes.Equal(out, want) {
		t.Fatalf("marked body:\n%s\nwant:\n%s", out, want)
	}
	next := markBody(markOpus, 14, markLong)
	if out, pending := send(t, next, markOpus, true); added(pending) || !bytes.Equal(out, next) {
		t.Fatal("a continuation on the same model must not be marked")
	}
}

func TestReturnMarkAfterGPT(t *testing.T) {
	marks := newReturnMarks()
	commitSteps(t, marks, markStep{markBody(markOpus, 2, markLong), markOpus})
	for steps := 3; steps <= 10; steps++ {
		commitSteps(t, marks, markStep{markBody(markGPT, steps, markLong), markGPT})
	}
	if _, pending := sendMark(marks, markBody(markOpus, 11, markLong), markOpus, nil); !added(pending) {
		t.Fatal("a return from a GPT model was not marked")
	}
}

func TestReturnMarkSkipsAnInjectedTail(t *testing.T) {
	// Opus's last request ended in a marked system message that later
	// requests do not repeat; the block before it still matches.
	first := claudeBody(markOpus, 2, markLong, blockAt{4, 0})
	first = append(first[:len(first)-2:len(first)-2], `,{"role":"system","content":[{"type":"text","text":"reminder","cache_control":`+markLong+`}]}]}`...)
	marks := newReturnMarks()
	commitSteps(t, marks, markStep{first, markOpus}, markStep{markBody(markSonnet, 10, markLong), markSonnet})
	out, pending := sendMark(marks, markBody(markOpus, 11, markLong), markOpus, nil)
	if !added(pending) || markControls(t, out)[blockAt{4, 0}] != markLong {
		t.Fatalf("return was not marked at the earlier block: %v", markControls(t, out))
	}
}

// The mark, not the breakpoint it replaced, is what the next return falls back
// to when the newest block does not repeat.
func TestReturnMarkIsRemembered(t *testing.T) {
	for name, breakpoints := range map[string][]blockAt{"replaced breakpoint": {{21, 1}}, "free slot": nil} {
		t.Run(name, func(t *testing.T) {
			back := claudeBody(markOpus, 11, markLong, breakpoints...)
			back = append(back[:len(back)-2:len(back)-2], `,{"role":"system","content":[{"type":"text","text":"reminder","cache_control":`+markLong+`}]}]}`...)
			marks := newReturnMarks()
			commitSteps(t, marks, markStep{markBody(markOpus, 2, markLong), markOpus}, markStep{markBody(markSonnet, 10, markLong), markSonnet},
				markStep{back, markOpus}, markStep{markBody(markSonnet, 20, markLong), markSonnet})
			out, pending := sendMark(marks, markBody(markOpus, 21, markLong), markOpus, nil)
			if want := claudeBody(markOpus, 21, markLong, blockAt{4, 0}, blockAt{42, 0}); !added(pending) || !bytes.Equal(out, want) {
				t.Fatalf("return was not marked at the previous mark: %v", markControls(t, out))
			}
		})
	}
}

func TestReturnMarkFreeSlot(t *testing.T) {
	// Without the tool call breakpoint the request has a free slot.
	back := claudeBody(markOpus, 11, markLong, blockAt{22, 0})
	out, pending := leaveAndReturn(t, markStep{back, markOpus}, nil)
	if !added(pending) || !bytes.Equal(out, claudeBody(markOpus, 11, markLong, blockAt{4, 0}, blockAt{22, 0})) {
		t.Fatalf("marked body: %s", out)
	}
	// A mark after the only message breakpoint is remembered last.
	early := claudeBody(markOpus, 11, markLong, blockAt{0, 0})
	if _, pending := leaveAndReturn(t, markStep{early, markOpus}, nil); !added(pending) || len(pending.points) != 2 || pending.points[1].message != 4 {
		t.Fatalf("points: %+v", pending.points)
	}
}

func TestReturnMarkTTL(t *testing.T) {
	for _, tc := range []struct {
		name          string
		first, second string
		wait          time.Duration
		want          bool
	}{
		{"5-minute entry inside its TTL", markShort, markShort, 4 * time.Minute, true},
		{"5-minute entry expired", markShort, markShort, 5 * time.Minute, false},
		{"1-hour entry, 5-minute request", markLong, markShort, 30 * time.Minute, true},
		{"5-minute entry, 1-hour request, expired", markShort, markLong, 6 * time.Minute, false},
		{"1-hour entry expired", markLong, markLong, time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			marks := newReturnMarks()
			clock := time.Unix(1_800_000_000, 0)
			marks.now = func() time.Time { return clock }
			commitSteps(t, marks, markStep{markBody(markOpus, 2, tc.first), markOpus}, markStep{markBody(markSonnet, 9, tc.second), markSonnet})
			clock = clock.Add(tc.wait)
			out, pending := sendMark(marks, markBody(markOpus, 10, tc.second), markOpus, nil)
			if added(pending) != tc.want {
				t.Fatalf("added = %v", added(pending))
			}
			// The mark takes the request's TTL so the order rule holds.
			if tc.want && markControls(t, out)[blockAt{4, 0}] != tc.second {
				t.Fatalf("mark control: %v", markControls(t, out))
			}
		})
	}
}

func TestReturnMarkSkips(t *testing.T) {
	back := markBody(markOpus, 11, markLong)
	for _, tc := range []struct {
		name   string
		back   markStep
		header http.Header
	}{
		{"subagent", markStep{back, markOpus}, http.Header{agentIDHeader: {"a1"}}},
		{"no session", markStep{bytes.Replace(back, []byte(markMetadata), []byte(`{"user_id":"opaque"}`), 1), markOpus}, nil},
		{"other session", markStep{bytes.Replace(back, []byte("mark-session"), []byte("other"), 1), markOpus}, nil},
		{"not a Claude model", markStep{back, "deepseek-flash"}, nil},
		{"earlier history changed", markStep{bytes.Replace(back, []byte(`"r0"`), []byte(`"edited"`), 1), markOpus}, nil},
		{"system changed", markStep{bytes.Replace(back, []byte(`"s2"`), []byte(`"s3"`), 1), markOpus}, nil},
		{"history rewound", markStep{markBody(markOpus, 1, markLong), markOpus}, nil},
		{"still within the lookback", markStep{markBody(markOpus, 8, markLong), markOpus}, nil},
		{"no spare breakpoint", markStep{bytes.Replace(claudeBody(markOpus, 11, markLong, blockAt{22, 0}), []byte(`"billing"}`), []byte(`"billing","cache_control":`+markLong+`}`), 1), markOpus}, nil},
		{"an earlier shorter TTL", markStep{bytes.Replace(back, []byte(`"s1","cache_control":`+markLong), []byte(`"s1","cache_control":`+markShort), 1), markOpus}, nil},
		{"breakpoint inside tool result content", markStep{bytes.Replace(back, []byte(`"content":"r5"`), []byte(`"content":[{"type":"text","text":"r5","cache_control":{"type":"ephemeral"}}]`), 1), markOpus}, nil},
		{"unknown TTL", markStep{bytes.Replace(back, []byte(`"s1","cache_control":`+markLong), []byte(`"s1","cache_control":{"type":"ephemeral","ttl":"2h"}`), 1), markOpus}, nil},
		{"automatic caching", markStep{bytes.Replace(claudeBody(markOpus, 11, markLong, blockAt{22, 0}), []byte(`"max_tokens":100`), []byte(`"max_tokens":100,"cache_control":`+markLong), 1), markOpus}, nil},
		{"string system", markStep{bytes.Replace(claudeBody(markOpus, 11, markLong, blockAt{22, 0}), []byte(`[{"type":"text","text":"billing"},{"type":"text","text":"s1","cache_control":`+markLong+`},{"type":"text","text":"s2","cache_control":`+markLong+`}]`), []byte(`"plain"`), 1), markOpus}, nil},
		{"not JSON", markStep{[]byte(`{"model":`), markOpus}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, pending := leaveAndReturn(t, tc.back, tc.header)
			if added(pending) || !bytes.Equal(out, tc.back.body) {
				t.Fatal("request was marked")
			}
		})
	}
}

func TestReturnMarkFreeSlotWithAutomaticCaching(t *testing.T) {
	// Automatic caching is the fourth slot: the mark replaces the message
	// breakpoint before it, and stays before the 1-hour automatic one.
	back := bytes.Replace(markBody(markOpus, 11, markLong), []byte(`"max_tokens":100`), []byte(`"max_tokens":100,"cache_control":`+markLong), 1)
	back = bytes.Replace(back, []byte(`"s2","cache_control":`+markLong), []byte(`"s2"`), 1)
	out, pending := leaveAndReturn(t, markStep{back, markOpus}, nil)
	if !added(pending) || len(markControls(t, out)) != 2 || markControls(t, out)[blockAt{4, 0}] != markLong {
		t.Fatalf("marked body: %v", markControls(t, out))
	}
}

func TestReturnMarkLookbackEdge(t *testing.T) {
	// The opus point is block 6 and each step adds three blocks: after 8 steps
	// the newest breakpoint is 18 blocks later, after 9 steps 21.
	for _, tc := range []struct {
		steps int
		want  bool
	}{{8, false}, {9, true}} {
		marks := newReturnMarks()
		commitSteps(t, marks, markStep{markBody(markOpus, 2, markLong), markOpus}, markStep{markBody(markSonnet, tc.steps-1, markLong), markSonnet})
		if _, pending := sendMark(marks, markBody(markOpus, tc.steps, markLong), markOpus, nil); added(pending) != tc.want {
			t.Fatalf("return after %d steps: added=%v", tc.steps, added(pending))
		}
	}
}

func TestReturnMarkSessionsAreBounded(t *testing.T) {
	marks := newReturnMarks()
	clock := time.Unix(1_800_000_000, 0)
	marks.now = func() time.Time { return clock }
	key := func(i int) sessionKey { return sha256.Sum256([]byte("s" + strconv.Itoa(i))) }
	for i := range markSessions + 5 {
		clock = clock.Add(time.Second)
		marks.commit(&pendingMark{session: key(i), model: markOpus})
	}
	if len(marks.sessions) != markSessions || marks.sessions[key(0)] != nil || marks.sessions[key(5)] == nil {
		t.Fatalf("sessions = %d; the least recently used must go first", len(marks.sessions))
	}
}

func TestTTLOrder(t *testing.T) {
	system := breakpoint{message: -1, block: -1, ttl: ttlLong}
	for _, tc := range []struct {
		name   string
		points []breakpoint
		add    breakpoint
		want   bool
	}{
		{"all long", []breakpoint{system, {message: 9, ttl: ttlLong}}, breakpoint{message: 4, ttl: ttlLong}, true},
		{"short after long", []breakpoint{system, {message: 9, ttl: ttlShort}}, breakpoint{message: 4, ttl: ttlLong}, true},
		{"long after a short mark", []breakpoint{system, {message: 9, ttl: ttlLong}}, breakpoint{message: 4, ttl: ttlShort}, false},
		{"short before a long mark", []breakpoint{{message: -1, block: -1, ttl: ttlShort}}, breakpoint{message: 4, ttl: ttlLong}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ttlOrderHolds(tc.points, tc.add); got != tc.want {
				t.Fatalf("ttlOrderHolds = %v", got)
			}
		})
	}
}

// TestReturnMarkRoute sends model switches and returns through the relay and
// checks the upstream bodies and the request records.
func TestReturnMarkRoute(t *testing.T) {
	bodies := make(chan []byte, 8)
	status := http.StatusOK
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodies <- body
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status != http.StatusOK {
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"invalid_request_error","message":"rejected"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"type":"message","model":"m","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(fake.Close)
	target, err := url.Parse(fake.URL + "/v1/messages")
	if err != nil {
		t.Fatal(err)
	}
	config := testConfig(t)
	native := &upstream{messages: target, mode: authOAuth}
	for _, id := range []string{markOpus, markSonnet} {
		config.models[id] = model{upstream: native, label: "anthropic"}
	}
	config.models["deepseek-flash"] = model{upstream: &upstream{messages: target, mode: authBearer, key: testServerKey}, label: "deepseek"}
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
	send(t, markBody("deepseek-flash", 11, markLong))
	sent := send(t, markBody(markOpus, 12, markLong))
	// The failed opus request did not move opus's point.
	if !bytes.Equal(sent, claudeBody(markOpus, 12, markLong, blockAt{4, 0}, blockAt{24, 0})) {
		t.Fatalf("return was not marked at the last opus breakpoint: %v", markControls(t, sent))
	}
	if strings.Count(logs.String(), `"return_mark":true`) != 1 {
		t.Fatalf("want one return_mark record: %s", logs.String())
	}

	t.Run("a rejected mark is not repeated", func(t *testing.T) {
		send(t, markBody(markSonnet, 20, markLong))
		status = http.StatusBadRequest
		if sent := send(t, markBody(markOpus, 21, markLong)); len(markControls(t, sent)) != 2 || markControls(t, sent)[blockAt{24, 0}] != markLong {
			t.Fatalf("return was not marked: %v", markControls(t, sent))
		}
		if sent := send(t, markBody(markOpus, 21, markLong)); !bytes.Equal(sent, markBody(markOpus, 21, markLong)) {
			t.Fatal("the retry after a rejected mark was marked again")
		}
	})
}

// FuzzReturnMark checks that a marked request stays valid JSON within the
// breakpoint limit, whatever the client sent.
func FuzzReturnMark(f *testing.F) {
	f.Add(markBody(markOpus, 11, markLong))
	f.Add(claudeBody(markOpus, 11, markShort, blockAt{22, 0}))
	f.Add(bytes.Replace(markBody(markOpus, 11, markLong), []byte(`"max_tokens":100`), []byte(`"max_tokens":100,"cache_control":`+markLong), 1))
	f.Add([]byte(`{"messages":[{"role":"user","content":"text"}]}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		marks := newReturnMarks()
		commitSteps(t, marks, markStep{markBody(markOpus, 2, markLong), markOpus}, markStep{markBody(markSonnet, 10, markLong), markSonnet})
		pending := marks.track(markOpus, json.RawMessage(markMetadata), http.Header{})
		out := marks.apply(body, pending)
		if bytes.Equal(out, body) {
			return
		}
		if !json.Valid(out) || bytes.Count(out, []byte(`"cache_control"`)) > maxBreakpoints {
			t.Fatalf("invalid marked request:\n%s", out)
		}
	})
}
