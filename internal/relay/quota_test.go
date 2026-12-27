package relay

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

const (
	quotaSecret      = "dummy-synthetic-key"
	syntheticQuotas  = `{"subscription":{"limit":987654,"requests":0},"planWeeklyLimit":{"nextRegenAt":"2026-12-27T14:10:00.250Z","percentRemaining":62,"nextRegenPercent":2}}`
	syntheticModelID = "hf:vendor/Open-Model"
)

// quotaRelay serves three Codex accounts, one Synthetic account and one route
// without a plan meter. upstream answers every HTTPS call; nil means that the
// call ended with its context. store is the shared Codex credential file.
func quotaRelay(t *testing.T, logs io.Writer, upstream func(*http.Request) *http.Response) (server *Server, clock *time.Time, store string) {
	t.Helper()
	store = writeFixture(t, "auth.json", codexCLIStore(t, codexToken(t, time.Now().Add(time.Hour))), 0o600)
	key := writeFixture(t, "synthetic", quotaSecret, 0o600)
	codex := `{"messages_url":"` + codexEndpoint + `","auth":{"mode":"codex_oauth","credential_file":"` + store + `"}},`
	config, err := LoadConfig(configFixture(t, func(body string) string {
		return strings.NewReplacer(
			`"upstreams":{`, `"upstreams":{"codex-personal":`+codex+`"codex-spare":`+codex+`"codex-work":`+codex+
				`"synthetic":{"messages_url":"https://api.synthetic.new/anthropic/v1/messages","auth":{"mode":"bearer","key_file":"`+key+`"}},`,
			`"models":{`, `"models":{"gpt-mini":{"upstream":"codex-personal"},"gpt":{"upstream":"codex-personal"},"gpt-spare":{"upstream":"codex-spare"},`+
				`"gpt-work":{"upstream":"codex-work","upstream_model":"gpt"},"`+syntheticModelID+`":{"upstream":"synthetic"},`,
		).Replace(body)
	}))
	if err != nil {
		t.Fatal(err)
	}
	server = NewServer(config, slog.New(slog.NewJSONHandler(logs, &slog.HandlerOptions{Level: LevelTrace})))
	t.Cleanup(server.closeIdleConnections)
	fake := reviewRoundTripper(func(r *http.Request) (*http.Response, error) {
		reply := upstream(r)
		if reply == nil {
			return nil, r.Context().Err()
		}
		reply.Request = r
		return reply, nil
	})
	server.transport.RegisterProtocol("https", reviewRoundTripper(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == syntheticHost {
			t.Error("a quota poll used the generation transport")
		}
		return fake(r)
	}))
	server.quotaTransport.RegisterProtocol("https", fake)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	server.quotas.now = func() time.Time { return now }
	return server, &now, store
}

func upstreamReply(status int, body string, header http.Header) *http.Response {
	if header == nil {
		header = http.Header{}
	}
	return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body))}
}

func headers(pairs ...string) http.Header {
	header := http.Header{}
	for pair := range slices.Chunk(pairs, 2) {
		header.Set(pair[0], pair[1])
	}
	return header
}

func readQuota(t *testing.T, server *Server) (quotaSnapshot, string) {
	t.Helper()
	out := httptest.NewRecorder()
	server.ServeHTTP(out, request(http.MethodGet, quotaPath, ""))
	if out.Code != http.StatusOK || out.Header().Get("Content-Type") != mediaJSON || out.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("status=%d headers=%v body=%s", out.Code, out.Header(), out.Body.String())
	}
	var snapshot quotaSnapshot
	if err := json.Unmarshal(out.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	return snapshot, out.Body.String()
}

func quotaEntry(t *testing.T, server *Server, label string) quotaAccount {
	t.Helper()
	snapshot, _ := readQuota(t, server)
	for _, entry := range snapshot.Accounts {
		if entry.Account == label {
			return entry
		}
	}
	t.Fatalf("account %q is not listed", label)
	return quotaAccount{}
}

// The golden file is the contract example that claude-model-router also tests.
func TestQuotaSnapshotContract(t *testing.T) {
	const balance = "731.55"
	var reply func() *http.Response
	var logs bytes.Buffer
	server, now, _ := quotaRelay(t, &logs, func(r *http.Request) *http.Response {
		if r.URL.Host != syntheticHost {
			return reply()
		}
		if r.Method != http.MethodGet || r.URL.String() != syntheticQuotasURL || r.Header.Get("Authorization") != "Bearer "+quotaSecret {
			t.Errorf("unexpected quota request: %s %s", r.Method, r.URL)
		}
		return upstreamReply(http.StatusOK, syntheticQuotas, nil)
	})
	send := func(model string, status int, body string, header http.Header) {
		t.Helper()
		reply = func() *http.Response { return upstreamReply(status, body, header) }
		out := httptest.NewRecorder()
		server.ServeHTTP(out, request(http.MethodPost, messagesPath, strings.Replace(planBody, testModel, model, 1)))
		if out.Code != status {
			t.Fatalf("%s: status=%d body=%s", model, out.Code, out.Body.String())
		}
	}
	const stream = "data: " + `{"type":"response.created","response":{"id":"resp","model":"gpt"}}` + "\n\n" +
		"data: " + `{"type":"response.completed","response":{"id":"resp","model":"gpt","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}` + "\n\n"
	*now = time.Date(2026, 12, 27, 11, 58, 40, 0, time.UTC)
	send("gpt", http.StatusOK, stream, headers("Content-Type", mediaSSE,
		"x-codex-primary-used-percent", "42.5", "x-codex-primary-window-minutes", "300", "x-codex-primary-reset-at", "1798380000",
		"x-codex-secondary-used-percent", "0", "x-codex-secondary-window-minutes", "10080", "x-codex-secondary-reset-at", "1798675200",
		"x-codex-other-primary-used-percent", "99", "x-codex-credits-balance", balance))
	*now = time.Date(2026, 12, 27, 11, 59, 30, 0, time.UTC)
	send("gpt-work", http.StatusTooManyRequests, `{"error":{"type":"usage_limit_reached","message":"private detail"}}`, headers(
		"x-codex-primary-used-percent", "100", "x-codex-primary-window-minutes", "300", "x-codex-primary-reset-at", "1798383600",
		"x-codex-secondary-used-percent", "71", "x-codex-secondary-window-minutes", "10080", "x-codex-secondary-reset-at", "1798675200"))
	// A failure without quota headers must not erase or refresh a reading.
	send("gpt-mini", http.StatusServiceUnavailable, "", nil)

	*now = time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	_, body := readQuota(t, server)
	want, err := os.ReadFile("testdata/quota-v1.json")
	if err != nil {
		t.Fatal(err)
	}
	if body != string(want) {
		t.Fatalf("snapshot differs from testdata/quota-v1.json:\n%s", body)
	}
	for _, private := range []string{quotaSecret, balance, "987654", "private detail", codexTestAccount} {
		if strings.Contains(body+logs.String(), private) {
			t.Errorf("snapshot or logs contain %q", private)
		}
	}
}

func TestQuotaExample(t *testing.T) {
	quotas := newQuotas(materializeConfig(t, exampleConfig(t, "synthetic.json")))
	if meter := quotas.meters[quotaSynthetic]; len(quotas.meters) != 1 || meter == nil || len(meter.models) != 2 {
		t.Fatalf("meters=%v", quotas.meters)
	}
}

func TestQuotaWithoutPlanAccounts(t *testing.T) {
	snapshot, body := readQuota(t, newTestRelay(t, testConfig(t)))
	if snapshot.Version != 1 || snapshot.Accounts == nil || len(snapshot.Accounts) != 0 {
		t.Fatalf("body=%s", body)
	}
}

func TestCodexWindows(t *testing.T) {
	const primary = "primary"
	const used, window, reset = "x-codex-primary-used-percent", "x-codex-primary-window-minutes", "x-codex-primary-reset-at"
	at := time.Unix(1798380000, 0).UTC()
	for _, tc := range []struct {
		name   string
		header http.Header
		want   []quotaWindow
	}{
		{"absent", headers(), nil},
		{"percentage missing", headers(window, "300", reset, "1798380000"), nil},
		{"percentage not a number", headers(used, "low", window, "300"), nil},
		{"NaN", headers(used, "NaN", window, "300"), nil},
		{"infinite", headers(used, "Inf", window, "300"), nil},
		{"negative", headers(used, "-1", window, "300"), nil},
		{"zero without a window", headers(used, "0"), nil},
		{"absent window as the provider sends it", headers("x-codex-secondary-used-percent", "0", "x-codex-secondary-window-minutes", "0", "x-codex-secondary-reset-at", "", "x-codex-secondary-reset-after-seconds", "0"), nil},
		{"zero in a window", headers(used, "0", window, "300"), []quotaWindow{{Name: primary, WindowSeconds: 18000}}},
		{"over 100", headers(used, "104.2", reset, "1798380000"), []quotaWindow{{Name: primary, UsedPercent: 100, ResetsAt: &at}}},
		{"unusable window and reset", headers(used, "7", window, "9223372036854775807", reset, "9223372036854775807"), []quotaWindow{{Name: primary, UsedPercent: 7}}},
		{"secondary only", headers("x-codex-secondary-used-percent", "7"), []quotaWindow{{Name: "secondary", UsedPercent: 7}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := codexWindows(tc.header); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestQuotaExpiredWindows(t *testing.T) {
	server, now, _ := quotaRelay(t, io.Discard, func(*http.Request) *http.Response {
		return upstreamReply(http.StatusOK, syntheticQuotas, nil)
	})
	scope := server.config.models["gpt-work"].upstream.codex.HistoryScope()
	reset := func(after time.Duration) string { return jsonNumber(now.Add(after).Unix()) }
	server.quotas.observe("codex-work", scope, headers(
		"x-codex-primary-used-percent", "90", "x-codex-primary-reset-at", reset(time.Hour),
		"x-codex-secondary-used-percent", "20", "x-codex-secondary-reset-at", reset(2*time.Hour)))
	*now = now.Add(time.Hour)
	if entry := quotaEntry(t, server, "codex-work"); entry.Status != quotaOK || len(entry.Windows) != 1 || entry.Windows[0].Name != "secondary" {
		t.Fatalf("entry=%+v", entry)
	}
	*now = now.Add(time.Hour)
	if entry := quotaEntry(t, server, "codex-work"); entry.Status != quotaUnknown || entry.Reason != quotaExpired || len(entry.Windows) != 0 || entry.ObservedAt != nil {
		t.Fatalf("entry=%+v", entry)
	}
}

// A new sign-in under the same upstream must not inherit the old usage.
func TestQuotaFollowsSignIn(t *testing.T) {
	server, _, store := quotaRelay(t, io.Discard, func(*http.Request) *http.Response {
		return upstreamReply(http.StatusOK, syntheticQuotas, nil)
	})
	source := server.config.models["gpt-work"].upstream.codex
	first := source.HistoryScope()
	full := headers("x-codex-primary-used-percent", "100", "x-codex-primary-window-minutes", "10080")
	server.quotas.observe("codex-work", first, full)
	if entry := quotaEntry(t, server, "codex-work"); entry.Status != quotaOK {
		t.Fatalf("entry=%+v", entry)
	}
	claims := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":` + jsonNumber(time.Now().Add(time.Hour).Unix()) + `,"https://api.openai.com/auth":{"chatgpt_account_id":"other-account"}}`))
	login := strings.ReplaceAll(codexCLIStore(t, "e30."+claims+".signature"), codexTestAccount, "other-account")
	if err := os.WriteFile(store, []byte(login), 0o600); err != nil {
		t.Fatal(err)
	}
	if second := source.HistoryScope(); second == "" || second == first {
		t.Fatal("the fixture did not change the account")
	}
	if entry := quotaEntry(t, server, "codex-work"); entry.Status != quotaUnknown || entry.Reason != quotaNoReading {
		t.Fatalf("entry=%+v", entry)
	}
}

func TestQuotaProvider(t *testing.T) {
	for _, tc := range []struct{ mode, url, want string }{
		{codexMode, codexEndpointDefault, quotaCodex},
		{planMode, planEndpoint, quotaCodex},
		{authBearer, "https://api.synthetic.new/anthropic/v1/messages", quotaSynthetic},
		{authAPIKey, "https://API.synthetic.new:443/anthropic/v1/messages", quotaSynthetic},
		{authBearer, "https://api.synthetic.new.example.com/v1/messages", ""},
		{authOAuth, "https://api.synthetic.new/anthropic/v1/messages", ""},
	} {
		target, err := endpoint(tc.url)
		if err != nil {
			t.Fatal(err)
		}
		if got := quotaProvider(&upstream{mode: tc.mode, messages: target}); got != tc.want {
			t.Errorf("%s %s = %q, want %q", tc.mode, tc.url, got, tc.want)
		}
	}
}

func jsonNumber(value int64) string {
	body, _ := json.Marshal(value)
	return string(body)
}

func TestSyntheticPoll(t *testing.T) {
	const unknownShape = "unknown_shape"
	for _, tc := range []struct {
		name, category string
		reply          func() *http.Response
	}{
		{"unauthorized", "http_401", func() *http.Response { return upstreamReply(http.StatusUnauthorized, syntheticQuotas, nil) }},
		{"moved", "http_302", func() *http.Response {
			return upstreamReply(http.StatusFound, "", headers("Location", "https://other.invalid/"))
		}},
		{"malformed", unknownShape, func() *http.Response { return upstreamReply(http.StatusOK, "<html>", nil) }},
		{"no weekly budget", unknownShape, func() *http.Response {
			return upstreamReply(http.StatusOK, `{"subscription":{"limit":135,"requests":0}}`, nil)
		}},
		{"null budget", unknownShape, func() *http.Response { return upstreamReply(http.StatusOK, `{"planWeeklyLimit":null}`, nil) }},
		{"changed type", unknownShape, func() *http.Response {
			return upstreamReply(http.StatusOK, `{"planWeeklyLimit":{"percentRemaining":"62%"}}`, nil)
		}},
		{"impossible share", unknownShape, func() *http.Response {
			return upstreamReply(http.StatusOK, `{"planWeeklyLimit":{"percentRemaining":162}}`, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			calls, next := 0, tc.reply
			server, now, _ := quotaRelay(t, &logs, func(*http.Request) *http.Response { calls++; return next() })
			if entry := quotaEntry(t, server, quotaSynthetic); entry.Status != quotaUnknown || entry.Reason != quotaUnavailable || len(entry.Windows) != 0 {
				t.Fatalf("entry=%+v", entry)
			}
			// A failed poll is spaced like a successful one and is reported once.
			_ = quotaEntry(t, server, quotaSynthetic)
			*now = now.Add(quotaPollEvery)
			_ = quotaEntry(t, server, quotaSynthetic)
			if records := jsonRecords(t, &logs, "quota poll failed"); calls != 2 || len(records) != 1 || records[0]["upstream"] != quotaSynthetic || records[0]["category"] != tc.category {
				t.Fatalf("calls=%d records=%v", calls, records)
			}
			next = func() *http.Response { return upstreamReply(http.StatusOK, syntheticQuotas, nil) }
			*now = now.Add(quotaPollEvery)
			read := *now
			if entry := quotaEntry(t, server, quotaSynthetic); entry.Status != quotaOK || entry.Windows[0].UsedPercent != 38 {
				t.Fatalf("entry=%+v", entry)
			}
			// A later failure keeps the reading and its age.
			next = tc.reply
			*now = now.Add(time.Hour)
			if entry := quotaEntry(t, server, quotaSynthetic); entry.Status != quotaOK || !entry.ObservedAt.Equal(read) || calls != 4 {
				t.Fatalf("entry=%+v calls=%d", entry, calls)
			}
		})
	}
	t.Run("a silent provider does not block a reader", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, _, _ := quotaRelay(t, io.Discard, func(r *http.Request) *http.Response { <-r.Context().Done(); return nil })
			start := time.Now()
			if entry := quotaEntry(t, server, quotaSynthetic); entry.Reason != quotaUnavailable || time.Since(start) != quotaPollTimeout {
				t.Fatalf("entry=%+v after %s", entry, time.Since(start))
			}
		})
	})
	t.Run("concurrent readers share one poll", func(t *testing.T) {
		calls := 0
		server, _, _ := quotaRelay(t, io.Discard, func(*http.Request) *http.Response {
			calls++
			return upstreamReply(http.StatusOK, syntheticQuotas, nil)
		})
		var readers sync.WaitGroup
		for range 8 {
			readers.Go(func() { _ = quotaEntry(t, server, quotaSynthetic) })
		}
		readers.Wait()
		if calls != 1 {
			t.Fatalf("calls=%d", calls)
		}
	})
}
