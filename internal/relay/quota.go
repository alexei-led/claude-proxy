package relay

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The quota snapshot is a versioned contract with local clients. docs/quota.md
// owns it, and testdata/quota-v1.json is the shared example.
const (
	quotaVersion = 1

	quotaCodex     = "codex"
	quotaSynthetic = "synthetic"

	quotaOK      = "ok"
	quotaUnknown = "unknown"

	quotaNoReading   = "no_reading"
	quotaExpired     = "expired"
	quotaUnavailable = "unavailable"

	quotaFromHeader = "header"
	quotaFromPoll   = "poll"
)

const (
	syntheticHost      = "api.synthetic.new"
	syntheticQuotasURL = "https://" + syntheticHost + "/v2/quotas"
	// quotaPollEvery also spaces failed polls.
	quotaPollEvery   = time.Minute
	quotaPollTimeout = 3 * time.Second
	maxQuotaBytes    = 64 << 10
	// maxQuotaMinutes and maxUnixSeconds reject values that no plan window has
	// and that a duration or an RFC 3339 year cannot hold.
	maxQuotaMinutes = 366 * 24 * 60
	maxUnixSeconds  = 253402300799
)

type quotaWindow struct {
	Name          string     `json:"name"`
	WindowSeconds int64      `json:"window_seconds,omitempty"`
	UsedPercent   float64    `json:"used_percent"`
	ResetsAt      *time.Time `json:"resets_at,omitempty"`
	NextRegenAt   *time.Time `json:"next_regen_at,omitempty"`
	RegenPercent  float64    `json:"regen_percent,omitempty"`
}

type quotaAccount struct {
	Account    string        `json:"account"`
	Provider   string        `json:"provider"`
	Models     []string      `json:"models"`
	Status     string        `json:"status"`
	Reason     string        `json:"reason,omitempty"`
	Source     string        `json:"source,omitempty"`
	ObservedAt *time.Time    `json:"observed_at,omitempty"`
	Windows    []quotaWindow `json:"windows"`
}

type quotaSnapshot struct {
	Version     int            `json:"version"`
	GeneratedAt time.Time      `json:"generated_at"`
	Accounts    []quotaAccount `json:"accounts"`
}

// quotaMeter holds the last reading of one configured upstream.
type quotaMeter struct {
	label    string
	provider string
	key      string        // only for a polled provider
	scope    func() string // the account signed in now; nil if it cannot change
	models   []string

	polling  sync.Mutex // one poll at a time; guards polledAt and failed
	polledAt time.Time
	failed   bool

	mu         sync.Mutex // guards the reading; never held during a call
	windows    []quotaWindow
	observedAt time.Time
	observedIn string // scope of the account that the reading belongs to
}

// quotas is the per-process quota state. Nothing is persisted.
type quotas struct {
	meters map[string]*quotaMeter
	now    func() time.Time
}

func newQuotas(config *Config) *quotas {
	state := &quotas{meters: make(map[string]*quotaMeter), now: time.Now}
	for id, entry := range config.models {
		provider := quotaProvider(entry.upstream)
		if provider == "" {
			continue
		}
		meter := state.meters[entry.label]
		if meter == nil {
			meter = &quotaMeter{label: entry.label, provider: provider}
			if provider == quotaSynthetic {
				meter.key = entry.upstream.key
			}
			if entry.upstream.codex != nil {
				meter.scope = entry.upstream.codex.HistoryScope
			}
			state.meters[entry.label] = meter
		}
		meter.models = append(meter.models, id)
	}
	for _, meter := range state.meters {
		slices.Sort(meter.models)
	}
	return state
}

// polled counts the accounts that a snapshot read can poll at the same time.
func (q *quotas) polled() int {
	count := 0
	for _, meter := range q.meters {
		if meter.provider == quotaSynthetic {
			count++
		}
	}
	return count
}

// quotaProvider names the plan meter of an upstream, or returns "".
func quotaProvider(route *upstream) string {
	switch route.mode {
	case codexMode, planMode:
		return quotaCodex
	case authBearer, authAPIKey:
		// endpoint accepts plain HTTP for loopback only, so this is HTTPS.
		if strings.EqualFold(route.messages.Hostname(), syntheticHost) {
			return quotaSynthetic
		}
	}
	return ""
}

// observe keeps the plan windows of one upstream reply. A reply without them,
// such as a gateway error, leaves the earlier reading in place.
func (q *quotas) observe(label, scope string, header http.Header) {
	if meter := q.meters[label]; meter != nil {
		if windows := codexWindows(header); len(windows) > 0 {
			meter.store(windows, scope, q.now())
		}
	}
}

func (m *quotaMeter) store(windows []quotaWindow, scope string, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.windows, m.observedIn, m.observedAt = windows, scope, now
}

// codexWindows reads the header names that the Codex client reads. Other
// x-codex-<limit>-* families meter limits that no model ID identifies.
func codexWindows(header http.Header) []quotaWindow {
	var windows []quotaWindow
	for _, name := range []string{"primary", "secondary"} {
		prefix := "X-Codex-" + name
		used, err := strconv.ParseFloat(header.Get(prefix+"-Used-Percent"), 64)
		if err != nil {
			continue
		}
		window := quotaWindow{Name: name}
		if minutes, err := strconv.ParseInt(header.Get(prefix+"-Window-Minutes"), 10, 64); err == nil && minutes > 0 && minutes <= maxQuotaMinutes {
			window.WindowSeconds = minutes * 60
		}
		if seconds, err := strconv.ParseInt(header.Get(prefix+"-Reset-At"), 10, 64); err == nil && seconds > 0 && seconds <= maxUnixSeconds {
			window.ResetsAt = quotaTime(time.Unix(seconds, 0))
		}
		// Like the Codex client, treat a bare zero as an absent window.
		if used == 0 && window.WindowSeconds == 0 && window.ResetsAt == nil {
			continue
		}
		if window.setUsed(used) {
			windows = append(windows, window)
		}
	}
	return windows
}

// setUsed reports whether used is a possible reading and caps it at 100.
func (w *quotaWindow) setUsed(used float64) bool {
	if math.IsNaN(used) || math.IsInf(used, 0) || used < 0 {
		return false
	}
	w.UsedPercent = min(used, 100)
	return true
}

func quotaTime(value time.Time) *time.Time {
	value = value.UTC().Truncate(time.Second)
	return &value
}

// syntheticWindows reads the weekly budget. It regains a share at intervals, so
// the next gain is not a reset. The field is absent from Synthetic's public
// documentation; any other shape gives no reading.
func syntheticWindows(body []byte) []quotaWindow {
	var reply struct {
		Weekly struct {
			Remaining *float64 `json:"percentRemaining"`
			RegenAt   any      `json:"nextRegenAt"`
			Regen     any      `json:"nextRegenPercent"`
		} `json:"planWeeklyLimit"`
	}
	if json.Unmarshal(body, &reply) != nil || reply.Weekly.Remaining == nil {
		return nil
	}
	window := quotaWindow{Name: "weekly"}
	if !window.setUsed(100 - *reply.Weekly.Remaining) {
		return nil
	}
	if text, ok := reply.Weekly.RegenAt.(string); ok {
		if at, err := time.Parse(time.RFC3339, text); err == nil {
			window.NextRegenAt = quotaTime(at)
		}
	}
	if regen, ok := reply.Weekly.Regen.(float64); ok && regen > 0 && regen <= 100 {
		window.RegenPercent = regen
	}
	return []quotaWindow{window}
}

// serveQuota writes the snapshot. A read can wait for one short quota poll; it
// never sends a model request.
func (s *Server) serveQuota(w http.ResponseWriter, r *http.Request) {
	// A poll serves every waiting reader, so it outlives the one that started it.
	ctx := context.WithoutCancel(r.Context())
	var polls sync.WaitGroup
	for _, meter := range s.quotas.meters {
		if meter.provider == quotaSynthetic {
			polls.Go(func() { s.pollSynthetic(ctx, meter) })
		}
	}
	polls.Wait()
	w.Header().Set("Content-Type", mediaJSON)
	w.Header().Set("Cache-Control", "no-store")
	encoder := json.NewEncoder(w)
	encoder.SetIndent("", "  ")
	_ = encoder.Encode(s.quotas.snapshot())
}

// pollSynthetic refreshes one meter unless it was polled recently. Concurrent
// readers wait for the same poll.
func (s *Server) pollSynthetic(ctx context.Context, meter *quotaMeter) {
	meter.polling.Lock()
	defer meter.polling.Unlock()
	now := s.quotas.now()
	if !meter.polledAt.IsZero() && now.Sub(meter.polledAt) < quotaPollEvery {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, quotaPollTimeout)
	defer cancel()
	windows, err := s.fetchSynthetic(ctx, meter.key)
	meter.polledAt = now
	if err == nil {
		meter.store(windows, "", now)
	} else if !meter.failed && s.logger != nil {
		// Report the change of state, not every failed poll.
		s.logger.LogAttrs(ctx, slog.LevelWarn, "quota poll failed", slog.String("upstream", meter.label), slog.String("category", err.Error()))
	}
	meter.failed = err != nil
}

// fetchSynthetic returns errors that name a cause and never quote the reply.
func (s *Server) fetchSynthetic(ctx context.Context, key string) ([]quotaWindow, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, syntheticQuotasURL, http.NoBody)
	if err != nil {
		return nil, errors.New("invalid_request")
	}
	req.Header.Set("Accept", mediaJSON)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", "claude-proxy")
	// RoundTrip does not follow a redirect, so the key goes to this host only.
	resp, err := s.quotaTransport.RoundTrip(req)
	if err != nil {
		return nil, errors.New(transportCause(err))
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("http_" + strconv.Itoa(resp.StatusCode))
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxQuotaBytes))
	if err != nil {
		return nil, errors.New(transportCause(err))
	}
	windows := syntheticWindows(body)
	if windows == nil {
		return nil, errors.New("unknown_shape")
	}
	return windows, nil
}

func (q *quotas) snapshot() quotaSnapshot {
	now := q.now()
	result := quotaSnapshot{Version: quotaVersion, GeneratedAt: *quotaTime(now), Accounts: make([]quotaAccount, 0, len(q.meters))}
	for _, label := range slices.Sorted(maps.Keys(q.meters)) {
		result.Accounts = append(result.Accounts, q.meters[label].account(now))
	}
	return result
}

// account reports a window only while its percentage can still be true. An
// account without one is unknown, which is not the same as unused.
func (m *quotaMeter) account(now time.Time) quotaAccount {
	m.mu.Lock()
	windows, observedIn, observedAt := m.windows, m.observedIn, m.observedAt
	m.mu.Unlock()
	if len(windows) > 0 && m.scope != nil && m.scope() != observedIn {
		// Another sign-in replaced the account. Its usage is not known yet, and
		// a client that avoids the account would never correct the old reading.
		windows = nil
	}
	entry := quotaAccount{Account: m.label, Provider: m.provider, Models: m.models, Status: quotaUnknown, Windows: []quotaWindow{}}
	for _, window := range windows {
		if window.ResetsAt == nil || window.ResetsAt.After(now) {
			entry.Windows = append(entry.Windows, window)
		}
	}
	switch {
	case len(entry.Windows) > 0:
		entry.Status, entry.Source, entry.ObservedAt = quotaOK, quotaFromHeader, quotaTime(observedAt)
		if m.provider == quotaSynthetic {
			entry.Source = quotaFromPoll
		}
	case len(windows) > 0:
		entry.Reason = quotaExpired
	case m.provider == quotaSynthetic:
		entry.Reason = quotaUnavailable
	default:
		entry.Reason = quotaNoReading
	}
	return entry
}
