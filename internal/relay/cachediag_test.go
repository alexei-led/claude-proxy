package relay

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	diagDeveloper = `{"type":"message","role":"developer","content":[{"type":"input_text","text":"system"}]}`
	diagUser      = `{"type":"message","role":"user","content":[{"type":"input_text","text":"task"}]}`
	diagTools     = `[{"type":"function","name":"Read"}]`
	diagHigh      = "high"
)

func diagCall(n int) string {
	return `{"type":"function_call","call_id":"c` + strconv.Itoa(n) + `","name":"Read","arguments":"{}"}`
}

func diagOutput(n int) string {
	return `{"type":"function_call_output","call_id":"c` + strconv.Itoa(n) + `","output":"x"}`
}

func diagRequest(model, effort, tools string, items ...string) []byte {
	return []byte(`{"model":"` + model + `","instructions":"","tools":` + tools + `,"reasoning":{"effort":"` + effort + `"},"input":[` + strings.Join(items, ",") + `]}`)
}

func TestCacheDiagnosticsCauses(t *testing.T) {
	diag := newCacheDiagnostics()
	clock := time.Unix(1_800_000_000, 0)
	diag.now = func() time.Time { return clock }
	main := []string{diagDeveloper, diagUser}
	step := func(t *testing.T, converted []byte, key, agent string, read, input int64) cacheRecord {
		t.Helper()
		clock = clock.Add(5 * time.Second)
		probe := diag.probe(converted, key, agent)
		if probe == nil {
			t.Fatal("probe rejected a translated request")
		}
		return diag.observe(probe, tokenCounts{input: input, cacheRead: read})
	}
	want := func(t *testing.T, got cacheRecord, cause, result string) {
		t.Helper()
		if got.cause != cause || got.result != result {
			t.Fatalf("cause=%s result=%s, want %s %s (%+v)", got.cause, got.result, cause, result, got)
		}
	}

	first := step(t, diagRequest("sol", diagHigh, diagTools, main...), "key", "", 0, 3000)
	want(t, first, causeNewChain, "n/a")
	if first.endings != 2 {
		t.Fatalf("initial developer block and user message are two endings, got %d", first.endings)
	}
	main = append(main, diagCall(1), diagCall(2), diagOutput(1), diagOutput(2))
	next := step(t, diagRequest("sol", diagHigh, diagTools, main...), "key", "", 3000, 200)
	want(t, next, causeNone, "hit")
	if next.common != 2 || next.endings != 1 || next.gap != 5*time.Second || next.prevPrompt != 3000 {
		t.Fatalf("a tool group is one ending after the common prefix: %+v", next)
	}

	t.Run("auxiliary request does not hide the predecessor", func(t *testing.T) {
		want(t, step(t, diagRequest("sol", diagHigh, diagTools, diagDeveloper, `{"type":"message","role":"user","content":[]}`), "key", "", 0, 2500), causeInput, "n/a")
		main = append(main, diagUser)
		got := step(t, diagRequest("sol", diagHigh, diagTools, main...), "key", "", 3200, 10)
		want(t, got, causeNone, "hit")
		if got.common != 6 {
			t.Fatalf("compared with the wrong predecessor: %+v", got)
		}
	})
	t.Run("a fork that repeats the whole history does not hide the predecessor", func(t *testing.T) {
		fork := append(append([]string{}, main...), `{"type":"message","role":"user","content":[{"type":"input_text","text":"suggest"}]}`)
		want(t, step(t, diagRequest("sol", diagHigh, `[]`, fork...), "key", "", 0, 3400), causeTools, "miss")
		main = append(main, diagCall(5), diagOutput(5))
		got := step(t, diagRequest("sol", diagHigh, diagTools, main...), "key", "", 3300, 10)
		want(t, got, causeNone, "hit")
		if got.common != len(main)-2 {
			t.Fatalf("compared with the fork: %+v", got)
		}
	})
	t.Run("effort change", func(t *testing.T) {
		main = append(main, diagCall(3), diagOutput(3))
		got := step(t, diagRequest("sol", "medium", diagTools, main...), "key", "", 0, 3300)
		want(t, got, causeEffort, "miss")
		if got.prevEffort != diagHigh {
			t.Fatalf("previous effort = %q", got.prevEffort)
		}
	})
	t.Run("tools change", func(t *testing.T) {
		want(t, step(t, diagRequest("sol", "medium", `[]`, main...), "key", "", 0, 3300), causeTools, "miss")
	})
	t.Run("history change names the first changed item", func(t *testing.T) {
		changed := append([]string{diagDeveloper, `{"type":"message","role":"user","content":[{"type":"input_text","text":"edited"}]}`}, main[2:]...)
		got := step(t, diagRequest("sol", "medium", `[]`, changed...), "key", "", 1000, 2300)
		want(t, got, causeInput, "partial")
		if got.common != 1 || got.diffKind != "message:user" {
			t.Fatalf("first change at %d (%s)", got.common, got.diffKind)
		}
	})
	t.Run("chains are separate per subagent and model", func(t *testing.T) {
		want(t, step(t, diagRequest("sol", "medium", `[]`, main...), "key", "agent-1", 0, 3300), causeNewChain, "n/a")
		want(t, step(t, diagRequest("terra", "medium", `[]`, main...), "key", "", 0, 3300), causeNewChain, "n/a")
		want(t, step(t, diagRequest("sol", "medium", `[]`, main...), "key", "", 3300, 0), causeNone, "hit")
	})
	t.Run("client roles and efforts are not logged", func(t *testing.T) {
		odd := append(append([]string{}, main[:2]...), `{"type":"message","role":"acme_codename","content":[]}`)
		got := step(t, diagRequest("sol", "acme_effort", `[]`, odd...), "key", "", 0, 3300)
		if got.diffKind != labelOther || got.prevEffort != "medium" {
			t.Fatalf("record: %+v", got)
		}
		if probe := diag.probe(diagRequest("sol", "acme_effort", `[]`, odd...), "key", ""); probe.shape.effort != labelOther {
			t.Fatalf("effort label = %q", probe.shape.effort)
		}
	})
	t.Run("missing cache key", func(t *testing.T) {
		want(t, step(t, diagRequest("sol", "medium", `[]`, main...), "", "", 0, 3300), causeNoKey, "n/a")
	})
	t.Run("stale predecessor is ignored", func(t *testing.T) {
		clock = clock.Add(diagMaxAge)
		want(t, step(t, diagRequest("sol", "medium", `[]`, main...), "key", "", 0, 3300), causeNewChain, "n/a")
	})
}

func TestCacheDiagnosticsBoundsChains(t *testing.T) {
	diag := newCacheDiagnostics()
	clock := time.Unix(1_800_000_000, 0)
	diag.now = func() time.Time { return clock }
	observe := func(key string) {
		clock = clock.Add(time.Second)
		diag.observe(diag.probe(diagRequest("sol", diagHigh, diagTools, diagDeveloper), key, ""), tokenCounts{input: 3000})
	}
	chainOf := func(key string) string {
		return diag.probe(diagRequest("sol", diagHigh, diagTools), key, "").chain + "\x00sol"
	}
	for i := range diagChains + 10 {
		observe("key-" + strconv.Itoa(i))
		if i == 0 {
			continue
		}
		observe("key-0") // keep the first chain in use
	}
	if len(diag.chains) != diagChains || diag.chains[chainOf("key-0")] == nil || diag.chains[chainOf("key-1")] != nil {
		t.Fatalf("chains = %d; the least recently used must go first", len(diag.chains))
	}
	clock = clock.Add(diagMaxAge + time.Second)
	observe("key-new")
	if len(diag.chains) != 1 {
		t.Fatalf("expired chains were kept: %d", len(diag.chains))
	}
}

func TestCacheDiagnosticsSkips(t *testing.T) {
	diag := newCacheDiagnostics()
	t.Run("an oversized input is not measured", func(t *testing.T) {
		items := make([]string, diagMaxItems+1)
		for i := range items {
			items[i] = diagUser
		}
		if diag.probe(diagRequest("sol", diagHigh, diagTools, items...), "key", "") != nil {
			t.Fatal("oversized input was measured")
		}
	})
	t.Run("a quiet log gets no probe", func(t *testing.T) {
		server := &Server{cacheDiag: diag, logger: slog.New(slog.NewJSONHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelWarn}))}
		w := &responseSummary{}
		server.probeCache(w, request(http.MethodPost, messagesPath, "{}"), diagRequest("sol", diagHigh, diagTools, diagUser), "key", true)
		if w.cacheProbe != nil {
			t.Fatal("probe made for a log that drops its record")
		}
	})
	t.Run("a failed request is not remembered", func(t *testing.T) {
		var logs bytes.Buffer
		server := &Server{cacheDiag: diag, logger: slog.New(slog.NewJSONHandler(&logs, nil))}
		w := &responseSummary{cacheProbe: diag.probe(diagRequest("sol", diagHigh, diagTools, diagUser), "key", ""), usage: &usageTap{seen: true}}
		for _, result := range []string{outcomeUpstreamErr, outcomeBroken, outcomeClientClosed} {
			server.logCacheDiagnostics(t.Context(), w, result)
		}
		if len(diag.chains) != 0 || logs.Len() != 0 {
			t.Fatalf("failed requests were recorded: %s", logs.String())
		}
	})
}

func TestAgentHeader(t *testing.T) {
	for _, tc := range []struct {
		name   string
		values []string
		want   string
	}{
		{"main chain", nil, ""},
		{"subagent", []string{"a1387eb0bc995d09b"}, "a1387eb0bc995d09b"},
		{"duplicate", []string{"a", "b"}, ""},
		{"control character", []string{"a\tb"}, ""},
		{"oversize", []string{strings.Repeat("a", maxAgentIDSize+1)}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			header := http.Header{}
			for _, value := range tc.values {
				header.Add(agentIDHeader, value)
			}
			if got := agentHeader(header); got != tc.want {
				t.Fatalf("agentHeader = %q, want %q", got, tc.want)
			}
		})
	}
}

// TestCodexCacheDiagnosticsLog runs two steps of one chain through a fake Codex
// backend and checks the hash-only record.
func TestCodexCacheDiagnosticsLog(t *testing.T) {
	previous := codexEndpoint
	codexEndpoint = codexTestEndpoint
	t.Cleanup(func() { codexEndpoint = previous })
	file := writeFixture(t, "auth.json", codexCLIStore(t, codexToken(t, time.Now().Add(time.Hour))), 0o600)
	path := codexConfig(t, `{"mode":"codex_oauth","credential_file":"`+file+`"}`)
	enabled := configFixtureRuntime(t, path, `{"cache_diagnostics":true}`)
	cached := []int{0, 4500}
	run := func(t *testing.T, configPath string) string {
		t.Helper()
		config, err := LoadConfig(configPath)
		if err != nil {
			t.Fatal(err)
		}
		var logs bytes.Buffer
		server := NewServer(config, slog.New(slog.NewJSONHandler(&logs, nil)))
		calls := 0
		fake := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			usage := `{"input_tokens":5000,"output_tokens":5,"input_tokens_details":{"cached_tokens":` + strconv.Itoa(cached[calls%2]) + `}}`
			calls++
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"type":"response.created","response":{"id":"resp_diag","model":"exact-model"}}`+"\n\n")
			_, _ = io.WriteString(w, "data: "+`{"type":"response.completed","response":{"id":"resp_diag","model":"exact-model","usage":`+usage+`,"output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`+"\n\n")
		}))
		t.Cleanup(fake.Close)
		pool := x509.NewCertPool()
		pool.AddCert(fake.Certificate())
		server.transport.TLSClientConfig.RootCAs = pool
		server.transport.TLSClientConfig.ServerName = testTLSServerName
		server.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			var dialer net.Dialer
			return dialer.DialContext(ctx, network, fake.Listener.Addr().String())
		}
		t.Cleanup(server.transport.CloseIdleConnections)
		const metadata = `"metadata":{"user_id":"{\"session_id\":\"private-session\"}"},`
		body := strings.Replace(strings.Replace(planBody, "{", `{"stream":true,`+metadata, 1), testModel, "gpt", 1)
		body = strings.Replace(body, "module example", "private-content", 1)
		for _, b := range []string{body, strings.TrimSuffix(body, `]}`) + `,{"role":"user","content":"more private-content"}]}`} {
			recorder := httptest.NewRecorder()
			server.ServeHTTP(recorder, request(http.MethodPost, messagesPath, b))
			if recorder.Code != http.StatusOK {
				t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
			}
		}
		return logs.String()
	}
	t.Run("off by default", func(t *testing.T) {
		if strings.Contains(run(t, path), "codex_cache") {
			t.Fatal("diagnostics logged without opt-in")
		}
	})
	logs := run(t, enabled)
	var records []map[string]any
	for line := range strings.Lines(logs) {
		var record map[string]any
		if json.Unmarshal([]byte(line), &record) == nil && record["msg"] == "codex_cache" {
			records = append(records, record)
		}
	}
	if len(records) != 2 {
		t.Fatalf("want two diagnostics records, got %d in %s", len(records), logs)
	}
	if records[0]["cause"] != causeNewChain || records[1]["cause"] != causeNone || records[1]["cache"] != "hit" ||
		records[1]["chain"] != records[0]["chain"] || records[1]["subagent"] != false || records[1]["first_changed"] != "-" {
		t.Fatalf("unexpected records: %v", records)
	}
	for _, secret := range []string{"private-session", "private-content", "go.mod", "Read"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("diagnostics leaked %q: %s", secret, logs)
		}
	}
}

func configFixtureRuntime(t *testing.T, path, runtime string) string {
	t.Helper()
	body, err := readPrivate(path, false, maxConfigBytes)
	if err != nil {
		t.Fatal(err)
	}
	return writeFixture(t, "runtime.json", strings.Replace(string(body), versionFragment, `"runtime":`+runtime+`,`+versionFragment, 1), 0o600)
}

// TestCodexHistoryPrefixIsStable replays a tool loop the way Claude Code does:
// each translated Codex reply joins the history, and every later request must
// begin with the exact input items of the one before. Otherwise the upstream
// prompt cache cannot match.
func TestCodexHistoryPrefixIsStable(t *testing.T) {
	const prefix = planScopedPrefix + "scope:"
	envelope := make([]byte, 89)
	envelope[0] = 0x80
	encrypted := base64.RawURLEncoding.EncodeToString(envelope)
	reasoning := `{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}],"encrypted_content":"` + encrypted + `"}`
	summaryOnly := `{"type":"reasoning","summary":[{"type":"summary_text","text":"plan"}]}`
	commentary := `{"type":"message","role":"assistant","phase":"commentary","content":[{"type":"output_text","text":"Checking files."}]}`
	call := func(id, name string) string {
		return `{"type":"function_call","call_id":"` + id + `","name":"` + name + `","arguments":"{\"path\":\"a\"}","status":"completed"}`
	}
	final := `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"Done."}]}`
	type step struct {
		output []string
		reply  []string // Claude Code user blocks answering the step
	}
	toolResult := func(id string) string {
		return `{"type":"tool_result","tool_use_id":"` + id + `","content":"result ` + id + `"}`
	}
	reminder := `{"type":"text","text":"<system-reminder>file changed</system-reminder>"}`
	steps := []step{
		{[]string{reasoning, commentary, call("call_1", "Read")}, []string{toolResult("call_1"), reminder}},
		{[]string{summaryOnly, call("call_2", "Read"), call("call_3", "Bash")}, []string{toolResult("call_2"), toolResult("call_3")}},
		{[]string{reasoning, final}, []string{`{"type":"text","text":"next question"}`}},
		{[]string{call("call_4", "Bash")}, []string{toolResult("call_4")}},
	}
	system := `[{"type":"text","text":"x-anthropic-billing-header: cc_version=2.1.348; cc_entrypoint=cli; cch=0a1b2;"},{"type":"text","text":"You are a coding agent.","cache_control":{"type":"ephemeral","ttl":"1h"}}]`
	tools := `[{"name":"Read","description":"read","input_schema":{"type":"object"}},{"name":"Bash","description":"run","input_schema":{"type":"object"}}]`
	messages := make([]string, 1, 1+2*len(steps))
	messages[0] = `{"role":"user","content":[{"type":"text","text":"task"}]}`
	// Claude Code moves its message breakpoint to the newest block on every request.
	body := func() []byte {
		last := messages[len(messages)-1]
		marked := strings.TrimSuffix(last, `}]}`) + `,"cache_control":{"type":"ephemeral","ttl":"1h"}}]}`
		all := append(append([]string{}, messages[:len(messages)-1]...), marked)
		return []byte(`{"model":"gpt","max_tokens":32000,"stream":true,"system":` + system + `,"tools":` + tools +
			`,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"messages":[` + strings.Join(all, ",") + `]}`)
	}
	translate := func(t *testing.T, original []byte) (map[string]json.RawMessage, []json.RawMessage) {
		t.Helper()
		converted, err := planRequest(t.Context(), "gpt-6.2-sol", rewritePlanHistory(original, prefix), "key", "")
		if err != nil {
			t.Fatal(err)
		}
		var fields map[string]json.RawMessage
		var input []json.RawMessage
		if json.Unmarshal(converted, &fields) != nil || json.Unmarshal(fields["input"], &input) != nil {
			t.Fatalf("invalid translation: %s", converted)
		}
		delete(fields, "input")
		return fields, input
	}
	prevFields, prevInput := translate(t, body())
	for i, s := range steps {
		original := body()
		events := "data: " + `{"type":"response.created","response":{"id":"r` + strconv.Itoa(i) + `"}}` + "\n\n" +
			"data: " + `{"type":"response.completed","response":{"id":"r` + strconv.Itoa(i) + `","status":"completed","output":[` + strings.Join(s.output, ",") + `]}}` + "\n\n"
		out := httptest.NewRecorder()
		if err := writePlanEvents(t.Context(), &responseSummary{ResponseWriter: out}, strings.NewReader(events), "gpt", original, nil, false, prefix); err != nil {
			t.Fatal(err)
		}
		var reply struct {
			Content json.RawMessage `json:"content"`
		}
		if json.Unmarshal(out.Body.Bytes(), &reply) != nil {
			t.Fatalf("invalid reply: %s", out.Body.String())
		}
		messages = append(messages, `{"role":"assistant","content":`+string(reply.Content)+`}`, `{"role":"user","content":[`+strings.Join(s.reply, ",")+`]}`)
		fields, input := translate(t, body())
		for key, value := range prevFields {
			if !bytes.Equal(fields[key], value) {
				t.Fatalf("step %d changed %s: %s -> %s", i, key, value, fields[key])
			}
		}
		if len(input) <= len(prevInput) {
			t.Fatalf("step %d did not extend the input", i)
		}
		for j := range prevInput {
			if !bytes.Equal(input[j], prevInput[j]) {
				t.Fatalf("step %d changed input item %d:\n%s\n%s", i, j, prevInput[j], input[j])
			}
		}
		prevFields, prevInput = fields, input
	}
	if replayed, _ := json.Marshal(prevInput); !bytes.Contains(replayed, []byte(encrypted)) {
		t.Fatal("encrypted reasoning was not replayed")
	}
}
