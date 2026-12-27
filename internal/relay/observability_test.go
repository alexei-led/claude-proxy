package relay

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testInfoLevel = "INFO"
const testWarnLevel = "WARN"

func TestRequestOutcome(t *testing.T) {
	cases := []struct {
		name                string
		summary             responseSummary
		aborted, clientGone bool
		want                string
	}{
		{"success", responseSummary{status: 200, forwarded: true}, false, false, outcomeOK},
		{"catalog", responseSummary{status: 200}, false, false, outcomeOK},
		{"local auth", responseSummary{status: 401, category: "authentication_error"}, false, false, outcomeRejected},
		{"local capacity", responseSummary{status: 429, category: "rate_limit_error"}, false, false, outcomeBusy},
		{"draining", responseSummary{status: 503, category: apiError}, false, false, outcomeBusy},
		{"provider 429", responseSummary{status: 429, forwarded: true}, false, false, outcomeUpstreamErr},
		{"provider 529", responseSummary{status: 529, forwarded: true}, false, false, outcomeUpstreamErr},
		{"stream error event", responseSummary{status: 200, forwarded: true, usage: &usageTap{errorType: "overloaded_error"}}, false, false, outcomeUpstreamErr},
		{"unreachable", responseSummary{status: 502, forwarded: true, category: apiError}, false, false, outcomeUnreachable},
		{"timeout", responseSummary{status: 504, forwarded: true, category: "timeout_error"}, false, false, outcomeTimeout},
		{"hangup before headers", responseSummary{status: 499, forwarded: true, category: apiError}, false, true, outcomeClientClosed},
		{"stream cut by upstream", responseSummary{status: 200, forwarded: true}, true, false, outcomeBroken},
		{"stream cut by client", responseSummary{status: 200, forwarded: true}, true, true, outcomeClientClosed},
		{"client write failed", responseSummary{status: 200, forwarded: true, writeFailed: true}, true, false, outcomeClientClosed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := requestOutcome(&tc.summary, tc.aborted, tc.clientGone); got != tc.want {
				t.Fatalf("outcome = %s, want %s", got, tc.want)
			}
		})
	}
}

func TestRequestLevel(t *testing.T) {
	cases := []struct {
		kind, result string
		retries      int
		want         slog.Level
	}{
		{kindMessages, outcomeOK, 0, slog.LevelInfo},
		{kindCountTokens, outcomeOK, 0, LevelTrace},
		{kindModels, outcomeOK, 0, LevelTrace},
		{kindMessages, outcomeOK, 1, slog.LevelInfo},
		{kindMessages, outcomeClientClosed, 0, slog.LevelInfo},
		{kindMessages, outcomeBroken, 0, slog.LevelWarn},
		{kindMessages, outcomeUpstreamErr, 0, slog.LevelWarn},
		{kindModels, outcomeRejected, 0, slog.LevelWarn},
		{kindMessages, outcomeBusy, 0, slog.LevelWarn},
	}
	for _, tc := range cases {
		if got := requestLevel(tc.kind, tc.result, tc.retries); got != tc.want {
			t.Errorf("%s/%s/%d level = %v, want %v", tc.kind, tc.result, tc.retries, got, tc.want)
		}
	}
}

const usageStream = "event: message_start\r\n" +
	`data: {"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":12,"cache_read_input_tokens":300,"cache_creation_input_tokens":40,"output_tokens":1}}}` + "\r\n\r\n" +
	"event: content_block_delta\n" +
	`data: {"type":"content_block_delta","delta":{"text":"\"usage\":{\"output_tokens\":999} message_delta"}}` + "\n\n" +
	": ping\n\n" +
	"event: message_delta\n" +
	`data: {"type":"message_delta","delta":{"stop_reason":"max_tokens"},"usage":{"output_tokens":56}}` + "\n\n" +
	"event: message_stop\ndata: {}\n\n"

func contentType(value string) http.Header { return http.Header{"Content-Type": {value}} }

func TestUsageTapReadsStreamInAnyChunking(t *testing.T) {
	for _, size := range []int{1, 7, 64, len(usageStream)} {
		tap := &usageTap{}
		tap.begin(contentType("text/event-stream; charset=utf-8"))
		for start := 0; start < len(usageStream); start += size {
			tap.write([]byte(usageStream[start:min(start+size, len(usageStream))]))
		}
		tap.finish()
		want := tokenCounts{input: 12, output: 56, cacheRead: 300, cacheWrite: 40}
		if !tap.seen || tap.tokens != want || tap.stopReason != "max_tokens" || tap.errorType != "" {
			t.Fatalf("chunk %d: tokens=%+v stop=%q error=%q", size, tap.tokens, tap.stopReason, tap.errorType)
		}
	}
}

func TestUsageTapStreamErrorAndLimits(t *testing.T) {
	tap := &usageTap{}
	tap.begin(contentType("text/event-stream"))
	huge := "event: message_delta\ndata: {\"usage\":{\"output_tokens\":7},\"pad\":\"" + strings.Repeat("x", maxTapLineBytes) + "\"}\n\n"
	tap.write([]byte(huge))
	tap.write([]byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"secret detail\"}}\n\n"))
	if tap.seen || tap.errorType != "overloaded_error" {
		t.Fatalf("oversized line parsed or error missed: seen=%v error=%q", tap.seen, tap.errorType)
	}
	tap = &usageTap{}
	tap.begin(contentType("text/event-stream"))
	tap.write([]byte("event: error\ndata: {\"error\":{\"type\":\"Bad Type\\u001b[2J\"}}\n\n"))
	if tap.errorType != "" {
		t.Fatalf("unsafe provider label kept: %q", tap.errorType)
	}
}

func TestUsageTapJSONResponses(t *testing.T) {
	cases := []struct {
		name, body          string
		wantTokens          tokenCounts
		wantStop, wantError string
		wantSeen            bool
	}{
		{"message", `{"type":"message","content":[],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":9}}`, tokenCounts{input: 5, output: 9}, "end_turn", "", true},
		{"error", `{"type":"error","error":{"type":"invalid_request_error","message":"no"}}`, tokenCounts{}, "", "invalid_request_error", false},
		{"not json", `<html>bad gateway</html>`, tokenCounts{}, "", "", false},
		{"too large", `{"usage":{"input_tokens":1},"pad":"` + strings.Repeat("x", maxTapJSONBytes) + `"}`, tokenCounts{}, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tap := &usageTap{}
			tap.begin(contentType("application/json"))
			half := len(tc.body) / 2
			tap.write([]byte(tc.body[:half]))
			tap.write([]byte(tc.body[half:]))
			tap.finish()
			if tap.tokens != tc.wantTokens || tap.stopReason != tc.wantStop || tap.errorType != tc.wantError || tap.seen != tc.wantSeen {
				t.Fatalf("tokens=%+v stop=%q error=%q seen=%v", tap.tokens, tap.stopReason, tap.errorType, tap.seen)
			}
		})
	}
}

func TestUpstreamRequestID(t *testing.T) {
	const anthropicID, genericID = "Request-Id", "X-Request-Id"
	cases := []struct {
		header http.Header
		want   string
	}{
		{http.Header{anthropicID: {"req_011CZ-abc.1:2"}}, "req_011CZ-abc.1:2"},
		{http.Header{genericID: {"gen-123"}}, "gen-123"},
		{http.Header{anthropicID: {"bad id\n"}, genericID: {"fallback"}}, "fallback"},
		{http.Header{anthropicID: {strings.Repeat("a", 129)}}, ""},
		{http.Header{}, ""},
	}
	for _, tc := range cases {
		if got := upstreamRequestID(tc.header); got != tc.want {
			t.Errorf("request ID = %q, want %q", got, tc.want)
		}
	}
}

func TestHistogramQuantile(t *testing.T) {
	var h histogram
	if h.quantile(0.5) != 0 {
		t.Fatal("empty histogram reported latency")
	}
	for _, d := range []time.Duration{50 * time.Millisecond, 80 * time.Millisecond, 400 * time.Millisecond, 3 * time.Second} {
		h.add(d)
	}
	if got := h.quantile(0.5); got != 100*time.Millisecond {
		t.Fatalf("p50 = %v", got)
	}
	if got := h.quantile(0.95); got != 5*time.Second {
		t.Fatalf("p95 = %v", got)
	}
	h.add(time.Hour)
	if got := h.quantile(1); got != 5*time.Minute {
		t.Fatalf("open bucket = %v", got)
	}
}

// jsonRecords decodes JSON log lines with a given message.
func jsonRecords(t *testing.T, logs *bytes.Buffer, message string) []map[string]any {
	t.Helper()
	var records []map[string]any
	for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
		if line == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("invalid log line %q: %v", line, err)
		}
		if record["msg"] == message {
			records = append(records, record)
		}
	}
	return records
}

func observedRelay(t *testing.T, handler http.HandlerFunc, level slog.Level) (*Server, *httptest.Server, *bytes.Buffer) {
	t.Helper()
	upstream := httptest.NewServer(handler)
	t.Cleanup(upstream.Close)
	config := testConfig(t)
	configureUpstream(t, config, upstream.URL, authNone, true)
	logs := &bytes.Buffer{}
	relay := NewServer(config, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: level, ReplaceAttr: NameLevel})))
	t.Cleanup(relay.transport.CloseIdleConnections)
	local := httptest.NewServer(relay)
	t.Cleanup(local.Close)
	return relay, local, logs
}

func TestStreamAccessRecordCarriesUsageAndTiming(t *testing.T) {
	relay, local, logs := observedRelay(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Request-Id", "req_dummy_1")
		_, _ = io.WriteString(w, usageStream)
	}, slog.LevelDebug)
	response, body := roundTrip(t, local.Client(), networkRequest(t, local.URL, messagesPath, testBody))
	if response.StatusCode != http.StatusOK || string(body) != usageStream {
		t.Fatalf("stream changed: %d", response.StatusCode)
	}
	local.Close() // waits for the handler, so the record exists
	records := jsonRecords(t, logs, "request")
	if len(records) != 1 {
		t.Fatalf("records = %v", records)
	}
	record := records[0]
	for key, want := range map[string]any{
		"level": "DEBUG", "outcome": outcomeOK, "upstream_request_id": "req_dummy_1", "stop_reason": "max_tokens",
		"input_tokens": 12.0, "output_tokens": 56.0, "cache_read_tokens": 300.0, "cache_write_tokens": 40.0,
	} {
		if record[key] != want {
			t.Errorf("%s = %v, want %v", key, record[key], want)
		}
	}
	if _, ok := record["ttfb"]; !ok {
		t.Error("ttfb missing")
	}
	stats := relay.Stats()
	if len(stats.Routes) != 1 || stats.Routes[0].OutputTokens != 56 || stats.Routes[0].Outcomes[outcomeOK] != 1 || stats.Routes[0].TTFBP50 == "" {
		t.Fatalf("stats = %+v", stats)
	}
}

// Claude Code asks for compressed responses. On an OAuth route the provider
// must still send plain bytes, or the relay cannot read usage from them.
func TestOAuthUsageWhenClientAcceptsCompression(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		if !strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			_, _ = io.WriteString(w, usageStream)
			return
		}
		w.Header().Set("Content-Encoding", "gzip")
		compressed := gzip.NewWriter(w)
		_, _ = io.WriteString(compressed, usageStream)
		_ = compressed.Close()
	}))
	t.Cleanup(upstream.Close)
	config := testConfig(t)
	configureUpstream(t, config, upstream.URL, authOAuth, true)
	logs := &bytes.Buffer{}
	relay := NewServer(config, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug, ReplaceAttr: NameLevel})))
	t.Cleanup(relay.transport.CloseIdleConnections)
	local := httptest.NewServer(relay)
	t.Cleanup(local.Close)

	request := networkRequest(t, local.URL, messagesPath, testBody)
	request.Header.Set("Authorization", "Bearer dummy-oauth")
	request.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	response, body := roundTrip(t, local.Client(), request)
	if response.StatusCode != http.StatusOK || response.Header.Get("Content-Encoding") != "" || string(body) != usageStream {
		t.Fatalf("response = %d %q, body changed: %t", response.StatusCode, response.Header.Get("Content-Encoding"), string(body) != usageStream)
	}
	local.Close()
	records := jsonRecords(t, logs, "request")
	if len(records) != 1 || records[0]["input_tokens"] != 12.0 || records[0]["cache_read_tokens"] != 300.0 || records[0]["cache_write_tokens"] != 40.0 {
		t.Fatalf("records = %v", records)
	}
}

func TestDefaultLevelOmitsRoutineSuccess(t *testing.T) {
	_, local, logs := observedRelay(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if strings.HasSuffix(r.URL.Path, "/count") {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"input_tokens":3}`)
			return
		}
		w.WriteHeader(http.StatusTooManyRequests)
	}, slog.LevelInfo)
	catalog, err := http.NewRequestWithContext(t.Context(), http.MethodGet, local.URL+modelsPath, http.NoBody)
	if err != nil {
		t.Fatal(err)
	}
	catalog.Host = testHost
	catalog.Header.Set(localKeyHeader, testToken)
	roundTrip(t, local.Client(), catalog)
	roundTrip(t, local.Client(), networkRequest(t, local.URL, countTokensPath, testBody))
	roundTrip(t, local.Client(), networkRequest(t, local.URL, messagesPath, testBody))
	local.Close()
	records := jsonRecords(t, logs, "request")
	if len(records) != 1 || records[0]["outcome"] != outcomeUpstreamErr || records[0]["level"] != testWarnLevel || records[0]["status"] != 429.0 {
		t.Fatalf("records = %v", records)
	}
}

func TestBrokenStreamIsNotLoggedAsSuccess(t *testing.T) {
	relay, local, logs := observedRelay(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: content_block_delta\ndata: {}\n\n")
		if err := http.NewResponseController(w).Flush(); err != nil {
			return
		}
		connection, _, err := http.NewResponseController(w).Hijack()
		if err == nil {
			_ = connection.Close()
		}
	}, slog.LevelInfo)
	response, err := local.Client().Do(networkRequest(t, local.URL, messagesPath, testBody))
	if err == nil {
		_, _ = io.Copy(io.Discard, response.Body)
		_ = response.Body.Close()
	}
	local.Close()
	records := jsonRecords(t, logs, "request")
	if len(records) != 1 || records[0]["outcome"] != outcomeBroken || records[0]["status"] != 200.0 || records[0]["level"] != testWarnLevel {
		t.Fatalf("records = %v", records)
	}
	if relay.Stats().Routes[0].Outcomes[outcomeBroken] != 1 {
		t.Fatal("broken stream not counted")
	}
}

func TestRetryReasonsAreLogged(t *testing.T) {
	var calls atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if calls.Add(1) < 3 {
			w.WriteHeader(statusOverloaded)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"usage":{"input_tokens":1,"output_tokens":2}}`)
	}))
	defer upstream.Close()
	config := testConfig(t)
	configureUpstream(t, config, upstream.URL, authNone, false)
	config.models[testModel].upstream.attempts = 3
	var logs bytes.Buffer
	relay := NewServer(config, slog.New(slog.NewJSONHandler(&logs, nil)))
	defer relay.transport.CloseIdleConnections()
	local := httptest.NewServer(relay)
	roundTrip(t, local.Client(), networkRequest(t, local.URL, messagesPath, testBody))
	local.Close()
	records := jsonRecords(t, &logs, "request")
	if len(records) != 1 || records[0]["retry_reasons"] != "529,529" || records[0]["retries"] != 2.0 || records[0]["level"] != testInfoLevel {
		t.Fatalf("records = %v", records)
	}
}

func TestStatsSummaryLogsOnlyNewTraffic(t *testing.T) {
	config := testConfig(t)
	var logs bytes.Buffer
	relay := NewServer(config, slog.New(slog.NewJSONHandler(&logs, nil)))
	record := func(kind, result string, ttfb time.Duration, tokens tokenCounts) {
		summary := &responseSummary{model: testModel, upstream: "u", forwarded: kind != kindModels, ttfb: ttfb,
			usage: &usageTap{seen: tokens != tokenCounts{}, tokens: tokens}}
		relay.stats.record(kind, summary, result, 2*ttfb)
	}
	record(kindMessages, outcomeOK, 300*time.Millisecond, tokenCounts{input: 10, output: 20})
	record(kindMessages, outcomeUpstreamErr, 80*time.Millisecond, tokenCounts{})
	record(kindMessages, outcomeClientClosed, 0, tokenCounts{})
	record(kindModels, outcomeOK, 0, tokenCounts{})
	record(kindQuota, outcomeOK, 0, tokenCounts{})
	relay.SetClients(2, true)
	first := relay.stats.copyRoutes()
	relay.logStats(t.Context(), map[routeKey]routeCounts{}, first, time.Minute)
	relay.logStats(t.Context(), first, relay.stats.copyRoutes(), time.Minute)
	records := jsonRecords(t, &logs, "stats")
	if len(records) != 1 {
		t.Fatalf("want one summary for the messages route only, got %v", records)
	}
	for key, want := range map[string]any{
		"registered_clients": 2.0, "tracking_uncertain": true, "active_requests": 0.0,
		"requests": 3.0, "failed": 1.0, "client_closed": 1.0, "input_tokens": 10.0, "output_tokens": 20.0,
		"ttfb_p50": float64(100 * time.Millisecond), "ttfb_p95": float64(500 * time.Millisecond),
	} {
		if records[0][key] != want {
			t.Errorf("%s = %v, want %v", key, records[0][key], want)
		}
	}
}

func TestStatsReporterLogsRemainderOnStop(t *testing.T) {
	config := testConfig(t)
	var logs bytes.Buffer
	relay := NewServer(config, slog.New(slog.NewJSONHandler(&logs, nil)))
	relay.statsEvery = time.Hour
	stop, done := make(chan struct{}), make(chan struct{})
	go func() { defer close(done); relay.reportStats(t.Context(), stop) }()
	relay.stats.record(kindMessages, &responseSummary{model: testModel, upstream: "u", forwarded: true}, outcomeOK, time.Second)
	close(stop)
	<-done
	if records := jsonRecords(t, &logs, "stats"); len(records) != 1 || records[0]["requests"] != 1.0 {
		t.Fatalf("final summary missing: %s", logs.String())
	}
}

func TestLogLevelConfiguration(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  slog.Level
		valid bool
	}{
		{"", slog.LevelError, true}, // the fallback passed below
		{"trace", LevelTrace, true},
		{"debug", slog.LevelDebug, true},
		{"warn", slog.LevelWarn, true},
		{"verbose", 0, false},
		{testInfoLevel, 0, false},
	} {
		path := configFixture(t, func(body string) string {
			if tc.value == "" {
				return body
			}
			return strings.Replace(body, versionFragment, `"runtime":{"log_level":"`+tc.value+`"},`+versionFragment, 1)
		})
		config, err := LoadConfig(path)
		if (err == nil) != tc.valid {
			t.Fatalf("%q: err = %v", tc.value, err)
		}
		if err == nil && config.LogLevel(slog.LevelError) != tc.want {
			t.Fatalf("%q: level = %v", tc.value, config.LogLevel(slog.LevelError))
		}
	}
}

func TestTraceLevelIsNamed(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: LevelTrace, ReplaceAttr: NameLevel}))
	logger.Log(t.Context(), LevelTrace, "request")
	if !strings.Contains(logs.String(), `"level":"TRACE"`) {
		t.Fatalf("trace level unnamed: %s", logs.String())
	}
}

func TestRelayRequestIDAndInfoSuccess(t *testing.T) {
	_, local, logs := observedRelay(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Relay-Request-Id") != "" {
			t.Error("relay ID sent upstream")
		}
		w.Header().Set("X-Relay-Request-Id", "provider-value")
		_, _ = io.WriteString(w, "ok")
	}, slog.LevelInfo)
	ids := make([]string, 0, 2)
	for range 2 {
		req := networkRequest(t, local.URL, messagesPath, testBody)
		req.Header.Set("X-Relay-Request-Id", "client-value")
		resp, body := roundTrip(t, local.Client(), req)
		if resp.StatusCode != http.StatusOK || string(body) != "ok" {
			t.Fatal("response changed")
		}
		ids = append(ids, resp.Header.Get("X-Relay-Request-Id"))
	}
	local.Close()
	records := jsonRecords(t, logs, "request")
	if len(records) != 2 || ids[0] == "" || ids[1] == "" || ids[0] == ids[1] {
		t.Fatalf("ids %v records %v", ids, records)
	}
	for i, id := range ids {
		if id == "provider-value" || id == "client-value" || records[i]["relay_request_id"] != id || records[i]["level"] != testInfoLevel || records[i]["outcome"] != outcomeOK {
			t.Fatalf("id %q record %v", id, records[i])
		}
		if _, ok := records[i]["request_bytes"]; ok {
			t.Fatalf("detailed INFO record: %v", records[i])
		}
	}
}

func TestAutoModeReviewRecordsAtDefaultInfoLevel(t *testing.T) {
	var logs bytes.Buffer
	relay := NewServer(testConfig(t), slog.New(slog.NewJSONHandler(&logs, nil)))
	w := &responseSummary{status: http.StatusOK, review: &safeguardReview{abstained: 1}}
	relay.logRequest(t.Context(), w, http.MethodPost, kindMessages, outcomeOK, time.Second)
	w.review = &safeguardReview{failure: "classifier_http_error", httpStatus: http.StatusUnauthorized}
	relay.logRequest(t.Context(), w, http.MethodPost, kindMessages, outcomeOK, time.Second)
	records := jsonRecords(t, &logs, "request")
	if len(records) != 2 || records[0]["review_requested"] != true || records[0]["review_abstained"] != float64(1) ||
		records[0]["level"] != testInfoLevel || records[1]["level"] != testWarnLevel ||
		records[1]["classifier_http_status"] != float64(http.StatusUnauthorized) || records[1]["review_failure"] == nil {
		t.Fatalf("missing review diagnostics: %v", records)
	}
}

func TestUnexpectedPanicIsFailure(t *testing.T) {
	for _, status := range []int{0, 200} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var logs bytes.Buffer
			relay := NewServer(testConfig(t), slog.New(slog.NewJSONHandler(&logs, nil)))
			w := &responseSummary{ResponseWriter: httptest.NewRecorder(), start: time.Now()}
			if status != 0 {
				w.WriteHeader(status)
			}
			func() {
				defer func() {
					if recover() != "private panic" {
						t.Error("panic not preserved")
					}
				}()
				func() { defer relay.finishRequest(t.Context(), w, "POST", kindMessages); panic("private panic") }()
			}()
			records := jsonRecords(t, &logs, "request")
			if len(records) != 1 || records[0]["outcome"] != "internal_error" || strings.Contains(logs.String(), "private panic") {
				t.Fatalf("records %v", records)
			}
			if relay.Stats().Routes[0].Outcomes["internal_error"] != 1 {
				t.Fatal("failure not counted")
			}
		})
	}
}

func TestPlanFailureCauseIsBounded(t *testing.T) {
	for _, tc := range []struct {
		code, cause string
		status      int
	}{{"rate_limit_exceeded", "rate_limit_exceeded", 429}, {"invalid_prompt", "invalid_prompt", 400}, {"private-provider-detail", "unknown_code", 502}} {
		for _, started := range []bool{false, true} {
			recorder := httptest.NewRecorder()
			w := &responseSummary{ResponseWriter: recorder}
			if started {
				w.WriteHeader(http.StatusOK)
			}
			err := writePlanFailure(w, []byte(`{"error":{"code":"`+tc.code+`"}}`))
			if err != nil || w.failureOrigin != failureProvider || w.failureCause != tc.cause || (!started && w.status != tc.status) || (started && w.status != http.StatusOK) {
				t.Fatalf("%+v started=%v: %+v err=%v", tc, started, w, err)
			}
		}
	}
}

func TestRelayIDOnInformationalAndLocalResponses(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(out http.ResponseWriter, _ *http.Request) {
		w := &responseSummary{ResponseWriter: out, relayID: "local-id"}
		w.Header().Set("X-Relay-Request-Id", "provider-id")
		w.WriteHeader(http.StatusEarlyHints)
		w.Header().Set("X-Relay-Request-Id", "provider-id")
		localError(w, http.StatusBadRequest)
	}))
	defer server.Close()
	var early string
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{Got1xxResponse: func(code int, header textproto.MIMEHeader) error {
		if code == http.StatusEarlyHints {
			early = header.Get("X-Relay-Request-Id")
		}
		return nil
	}}), http.MethodGet, server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := server.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest || early == "" || resp.Header.Get("X-Relay-Request-Id") != early {
		t.Fatalf("status=%d early=%q final=%q", resp.StatusCode, early, resp.Header.Get("X-Relay-Request-Id"))
	}
}

func TestTrailerCannotReplaceRelayID(t *testing.T) {
	resp := &http.Response{Trailer: http.Header{"X-Relay-Request-Id": {"provider-value"}}, Body: io.NopCloser(strings.NewReader("body"))}
	body := &cleanTrailers{ReadCloser: resp.Body, response: resp}
	_, _ = io.ReadAll(body)
	if resp.Trailer.Get("X-Relay-Request-Id") != "" {
		t.Fatal("provider trailer retained")
	}
}

func TestOAuthDoesNotForwardClientRelayID(t *testing.T) {
	in := http.Header{"X-Relay-Request-Id": {"client-id"}}
	out := outboundHeaders(in, &upstream{mode: authOAuth}, "Bearer token")
	if got := out.Get("X-Relay-Request-Id"); got != "" {
		t.Fatalf("relay ID forwarded: %q", got)
	}
}

func TestCredentialUnavailableIsNotLocalBusy(t *testing.T) {
	expires := time.Now().Add(-time.Hour)
	file := writeFixture(t, "pi.json", `{"openai-codex-work":{"type":"oauth","access":"`+codexToken(t, expires)+`","refresh":"refresh","expires":`+strconv.FormatInt(expires.UnixMilli(), 10)+`,"accountId":"`+codexTestAccount+`"}}`, 0o600)
	if err := os.WriteFile(file+".lock", []byte("occupied"), 0o600); err != nil {
		t.Fatal(err)
	}
	config, err := LoadConfig(codexConfig(t, `{"mode":"codex_oauth","credential_file":"`+file+`","credential":"openai-codex-work"}`))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	server := NewServer(config, slog.New(slog.NewJSONHandler(&logs, nil)))
	t.Cleanup(server.transport.CloseIdleConnections)
	recorder := httptest.NewRecorder()
	server.ServeHTTP(recorder, request(http.MethodPost, messagesPath, strings.Replace(planBody, testModel, "gpt", 1)))
	if recorder.Code != http.StatusServiceUnavailable || recorder.Body.String() != string(planErrorBody(http.StatusServiceUnavailable)) {
		t.Fatalf("status=%d body=%s", recorder.Code, recorder.Body.String())
	}
	records := jsonRecords(t, &logs, "request")
	if len(records) != 1 || records[0]["outcome"] != outcomeAuthFailure || records[0]["failure_origin"] != "credential" || records[0]["failure_cause"] != reviewStatusUnavailable {
		t.Fatalf("records=%v", records)
	}
	routes := server.Stats().Routes
	if len(routes) != 1 || routes[0].Outcomes[outcomeAuthFailure] != 1 || routes[0].Outcomes[outcomeBusy] != 0 {
		t.Fatalf("stats=%+v", routes)
	}
}

func TestTransportCauses(t *testing.T) {
	const privateDetail = "private"
	const tlsCause = "tls"
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"redirect", errRedirectRejected, "redirect_rejected"},
		{"upgrade", errUpgradeRejected, "upgrade_rejected"},
		{"tls certificate", &tls.CertificateVerificationError{Err: errors.New(privateDetail)}, tlsCause},
		{"tls authority", x509.UnknownAuthorityError{}, tlsCause},
		{"tls record", tls.RecordHeaderError{}, tlsCause},
		{"dns", &net.DNSError{Err: privateDetail, Name: privateDetail}, "dns"},
		{"dial", &net.OpError{Op: reasonDial, Err: errors.New(privateDetail)}, reasonDial},
		{"deadline", context.DeadlineExceeded, outcomeTimeout},
		{"network timeout", &net.DNSError{Err: privateDetail, IsTimeout: true}, outcomeTimeout},
		{"other error", errors.New(privateDetail), failureTransport},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := transportCause(fmt.Errorf("outer: %w", tc.err)); got != tc.want {
				t.Fatalf("cause=%q want=%q", got, tc.want)
			}
		})
	}
}

func TestProviderErrorBodyAndEventCauses(t *testing.T) {
	for _, tc := range []struct{ name, contentType, body, cause string }{
		{"json", "application/json", `{"type":"error","error":{"type":"api_error"}}`, "error_body"},
		{"sse", "text/event-stream", "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"api_error\"}}\n\n", "error_event"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, local, logs := observedRelay(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}, slog.LevelInfo)
			resp, body := roundTrip(t, local.Client(), networkRequest(t, local.URL, messagesPath, testBody))
			local.Close()
			records := jsonRecords(t, logs, "request")
			if resp.StatusCode != http.StatusOK || string(body) != tc.body || len(records) != 1 || records[0]["outcome"] != outcomeUpstreamErr || records[0]["failure_cause"] != tc.cause {
				t.Fatalf("status=%d body=%q records=%v", resp.StatusCode, body, records)
			}
		})
	}
}

func TestRetriedTokenCountKeepsInfoDetails(t *testing.T) {
	for _, level := range []slog.Level{slog.LevelInfo, slog.LevelDebug} {
		t.Run(level.String(), func(t *testing.T) {
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if calls.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				}
				w.Header().Set("Request-Id", "provider-id")
				_, _ = io.WriteString(w, `{"input_tokens":3}`)
			}))
			defer upstream.Close()
			config := testConfig(t)
			configureUpstream(t, config, upstream.URL, authNone, true)
			config.models[testModel].upstream.attempts = 2
			var logs bytes.Buffer
			server := NewServer(config, slog.New(slog.NewJSONHandler(&logs, &slog.HandlerOptions{Level: level})))
			defer server.transport.CloseIdleConnections()
			local := httptest.NewServer(server)
			response, body := roundTrip(t, local.Client(), networkRequest(t, local.URL, countTokensPath, testBody))
			local.Close()
			records := jsonRecords(t, &logs, "request")
			if response.StatusCode != http.StatusOK || string(body) != `{"input_tokens":3}` || len(records) != 1 || records[0]["level"] != testInfoLevel || records[0]["retries"] != 1.0 || records[0]["upstream_request_id"] != "provider-id" || records[0]["request_bytes"] == nil || records[0]["ttfb"] == nil {
				t.Fatalf("status=%d body=%s records=%v", response.StatusCode, body, records)
			}
		})
	}
}

type cancelReadConn struct {
	net.Conn
	reads   int
	waiting chan struct{}
}

func (c *cancelReadConn) Read(p []byte) (int, error) {
	c.reads++
	if c.reads == 2 {
		close(c.waiting)
	}
	return c.Conn.Read(p)
}

func TestPlanCancellationAfterProviderHeadersHasNoProviderCause(t *testing.T) {
	dir := planRegistration(t, "test-token")
	config, err := LoadConfig(configFixture(t, func(s string) string {
		return strings.NewReplacer("http://127.0.0.1:12345/native/messages", planEndpoint, oauthFragment, `"mode":"chatgpt_plan","account_dir":"`+dir+`"`).Replace(s)
	}))
	if err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	server := NewServer(config, slog.New(slog.NewJSONHandler(&logs, nil)))
	defer server.transport.CloseIdleConnections()
	waiting := make(chan struct{})
	server.transport.DialTLSContext = func(ctx context.Context, _, _ string) (net.Conn, error) {
		client, peer := net.Pipe()
		go func() {
			defer func() { _ = peer.Close() }()
			req, err := http.ReadRequest(bufio.NewReader(peer))
			if err != nil {
				return
			}
			_, _ = io.Copy(io.Discard, req.Body)
			_, _ = io.WriteString(peer, "HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\n\r\n")
			<-ctx.Done()
		}()
		return &cancelReadConn{Conn: client, waiting: waiting}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	recorder := httptest.NewRecorder()
	req := request(http.MethodPost, messagesPath, planBody).WithContext(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		server.ServeHTTP(recorder, req)
	}()
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("provider response was not read")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("request did not finish")
	}
	records := jsonRecords(t, &logs, "request")
	if recorder.Code != statusClientClosed || recorder.Body.String() != string(planErrorBody(statusClientClosed)) || len(records) != 1 || records[0]["outcome"] != outcomeClientClosed || records[0]["failure_origin"] != nil || records[0]["failure_cause"] != nil {
		t.Fatalf("status=%d body=%s records=%v", recorder.Code, recorder.Body.String(), records)
	}
}
