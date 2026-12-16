package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/maphash"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Cache diagnostics compare each translated Codex request with the previous
// request of the same chain and model. They keep and log hashes, counts and
// item kinds only, never request content.
const (
	diagChains     = 128
	diagPerChain   = 2 // tolerate one interleaved auxiliary request
	diagMaxAge     = 6 * time.Hour
	diagMinPrompt  = 2000
	agentIDHeader  = "X-Claude-Code-Agent-Id"
	maxAgentIDSize = 64
)

// Causes, in the order OpenAI's prompt cache diagnostics report them.
const (
	causeNoKey        = "no_cache_key"
	causeNewChain     = "new_chain"
	causeTier         = "service_tier_changed"
	causeTools        = "tools_changed"
	causeFormat       = "text_format_changed"
	causeInstructions = "instructions_changed"
	causeEffort       = "reasoning_effort_changed"
	causeInput        = "input_changed"
	causeNone         = "none"
)

// Input item kinds that can end an implicit cache lookup boundary.
const (
	kindDeveloper  = "message:developer"
	kindUser       = "message:user"
	kindToolOutput = "function_call_output"
)

type cacheShape struct {
	model, effort, tier         string
	tools, format, instructions uint64
	items                       []uint64
	kinds                       []string
}

// cacheProbe is one request's shape, measured before it is sent.
type cacheProbe struct {
	chain    string // opaque: derived from the relay cache key, never a session ID
	subagent bool
	shape    cacheShape
}

type diagEntry struct {
	shape  cacheShape
	prompt int64
	at     time.Time
}

type diagChain struct {
	recent []diagEntry
	used   time.Time
}

type cacheDiagnostics struct {
	mu     sync.Mutex
	seed   maphash.Seed
	chains map[string]*diagChain
	now    func() time.Time
}

func newCacheDiagnostics() *cacheDiagnostics {
	return &cacheDiagnostics{seed: maphash.MakeSeed(), chains: make(map[string]*diagChain), now: time.Now}
}

// probe measures a translated request. The chain combines the relay cache key
// with Claude Code's per-subagent header, so main and each subagent compare
// only with their own history.
func (d *cacheDiagnostics) probe(converted []byte, cacheKey, agentID string) *cacheProbe {
	var request struct {
		Model        string            `json:"model"`
		Instructions json.RawMessage   `json:"instructions"`
		Input        []json.RawMessage `json:"input"`
		Tools        json.RawMessage   `json:"tools"`
		ToolChoice   json.RawMessage   `json:"tool_choice"`
		Parallel     json.RawMessage   `json:"parallel_tool_calls"`
		Text         json.RawMessage   `json:"text"`
		Tier         string            `json:"service_tier"`
		Reasoning    struct {
			Effort string `json:"effort"`
		} `json:"reasoning"`
	}
	if json.Unmarshal(converted, &request) != nil {
		return nil
	}
	probe := &cacheProbe{subagent: agentID != ""}
	if cacheKey != "" {
		sum := sha256.Sum256([]byte(cacheKey + "\x00" + agentID))
		probe.chain = hex.EncodeToString(sum[:4])
	}
	shape := &probe.shape
	shape.model, shape.tier = boundedLabel(request.Model), tokenLabel(request.Tier)
	shape.effort = tokenLabel(request.Reasoning.Effort)
	shape.tools = d.hash(request.Tools, request.ToolChoice, request.Parallel)
	shape.format = d.hash(request.Text)
	shape.instructions = d.hash(request.Instructions)
	shape.items = make([]uint64, len(request.Input))
	shape.kinds = make([]string, len(request.Input))
	for i, item := range request.Input {
		shape.items[i] = d.hash(item)
		shape.kinds[i] = itemKind(item)
	}
	return probe
}

func (d *cacheDiagnostics) hash(parts ...[]byte) uint64 {
	var h maphash.Hash
	h.SetSeed(d.seed)
	for _, part := range parts {
		_, _ = h.Write(part)
		_ = h.WriteByte(0)
	}
	return h.Sum64()
}

func itemKind(item []byte) string {
	var head struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	if json.Unmarshal(item, &head) != nil {
		return "invalid"
	}
	kind := tokenLabel(head.Type)
	if kind == "" {
		return "other"
	}
	if role := tokenLabel(head.Role); role != "" {
		kind += ":" + role
	}
	return kind
}

// endingAt reports whether item i ends a message OpenAI can use as an implicit
// cache lookup boundary: a user message, the last tool response of a
// consecutive group, or the last developer message of the initial group.
func endingAt(kinds []string, i int) bool {
	next := ""
	if i+1 < len(kinds) {
		next = kinds[i+1]
	}
	switch kinds[i] {
	case kindUser:
		return true
	case kindToolOutput:
		return next != kindToolOutput
	case kindDeveloper:
		for _, kind := range kinds[:i] {
			if kind != kindDeveloper {
				return false
			}
		}
		return next != kindDeveloper
	}
	return false
}

// cacheRecord is the outcome of one observed request.
type cacheRecord struct {
	cause, result, diffKind string
	prevEffort              string
	items, common, endings  int
	prevPrompt              int64
	gap                     time.Duration
}

// observe compares a completed request with the closest earlier request of its
// chain on the same model, then remembers it.
func (d *cacheDiagnostics) observe(probe *cacheProbe, tokens tokenCounts) cacheRecord {
	shape := probe.shape
	record := cacheRecord{items: len(shape.items), diffKind: "-", result: "n/a", cause: causeNoKey}
	if probe.chain == "" {
		return record
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	key := probe.chain + "\x00" + shape.model
	chain := d.chains[key]
	var prev *diagEntry
	if chain != nil {
		// Prefer the entry this request extends furthest, then the newest: an
		// auxiliary request between two chain steps must not hide the real
		// predecessor.
		best := -1
		for i := range chain.recent {
			entry := &chain.recent[i]
			if now.Sub(entry.at) > diagMaxAge {
				continue
			}
			if common := commonPrefix(entry.shape.items, shape.items); common >= best {
				prev, best = entry, common
			}
		}
	}
	if prev == nil {
		record.cause = causeNewChain
		record.endings = countEndings(shape.kinds, 0)
	} else {
		record.common = commonPrefix(prev.shape.items, shape.items)
		record.endings = countEndings(shape.kinds, record.common)
		record.gap = now.Sub(prev.at).Round(time.Second)
		record.prevPrompt = prev.prompt
		record.cause = changeCause(prev.shape, shape, record.common)
		if record.cause == causeEffort {
			record.prevEffort = prev.shape.effort
		}
		if record.common < len(shape.kinds) && record.common < len(prev.shape.items) {
			record.diffKind = shape.kinds[record.common]
		}
		prompt := tokens.input + tokens.cacheRead + tokens.cacheWrite
		if prev.prompt > diagMinPrompt && prompt*10 >= prev.prompt*9 {
			switch {
			case tokens.cacheRead*10 >= prev.prompt*8:
				record.result = "hit"
			case tokens.cacheRead*10 < prev.prompt*2:
				record.result = "miss"
			default:
				record.result = "partial"
			}
		}
	}
	d.remember(key, diagEntry{shape: shape, prompt: tokens.input + tokens.cacheRead + tokens.cacheWrite, at: now}, now)
	return record
}

func (d *cacheDiagnostics) remember(key string, entry diagEntry, now time.Time) {
	chain := d.chains[key]
	if chain == nil {
		if len(d.chains) >= diagChains {
			oldest := ""
			for name, candidate := range d.chains {
				if oldest == "" || candidate.used.Before(d.chains[oldest].used) {
					oldest = name
				}
			}
			delete(d.chains, oldest)
		}
		chain = &diagChain{}
		d.chains[key] = chain
	}
	chain.used = now
	chain.recent = append(chain.recent, entry)
	if len(chain.recent) > diagPerChain {
		chain.recent = chain.recent[len(chain.recent)-diagPerChain:]
	}
}

func changeCause(prev, next cacheShape, common int) string {
	switch {
	case prev.tier != next.tier:
		return causeTier
	case prev.tools != next.tools:
		return causeTools
	case prev.format != next.format:
		return causeFormat
	case prev.instructions != next.instructions:
		return causeInstructions
	case prev.effort != next.effort:
		return causeEffort
	case common < len(prev.items):
		return causeInput
	}
	return causeNone
}

func commonPrefix(a, b []uint64) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
}

func countEndings(kinds []string, from int) int {
	count := 0
	for i := from; i < len(kinds); i++ {
		if endingAt(kinds, i) {
			count++
		}
	}
	return count
}

func (r cacheRecord) attrs(probe *cacheProbe, tokens tokenCounts) []slog.Attr {
	attrs := []slog.Attr{
		slog.String("chain", probe.chain), slog.Bool("subagent", probe.subagent),
		slog.String("model", probe.shape.model), slog.String("effort", probe.shape.effort),
		slog.String("cause", r.cause), slog.String("cache", r.result),
		slog.Int("items", r.items), slog.Int("common_items", r.common), slog.String("first_changed", r.diffKind),
		slog.Int("new_endings", r.endings),
		slog.Int64("input_tokens", tokens.input), slog.Int64("cache_read_tokens", tokens.cacheRead),
		slog.Int64("previous_prompt_tokens", r.prevPrompt), slog.Duration("gap", r.gap),
	}
	if r.prevEffort != "" {
		attrs = append(attrs, slog.String("previous_effort", r.prevEffort))
	}
	if probe.shape.tier != "" {
		attrs = append(attrs, slog.String("service_tier", probe.shape.tier))
	}
	return attrs
}

// probeCache measures a translated Codex request when diagnostics are on.
func (s *Server) probeCache(w *responseSummary, r *http.Request, converted []byte, cacheKey string, codex bool) {
	if s.cacheDiag != nil && codex {
		w.cacheProbe = s.cacheDiag.probe(converted, cacheKey, agentHeader(r.Header))
	}
}

// logCacheDiagnostics records one completed Codex request. Failed and
// interrupted requests write no cache entry, so they are not compared.
func (s *Server) logCacheDiagnostics(ctx context.Context, w *responseSummary, result string) {
	probe := w.cacheProbe
	if probe == nil || s.cacheDiag == nil || result != outcomeOK || w.usage == nil || !w.usage.seen {
		return
	}
	record := s.cacheDiag.observe(probe, w.usage.tokens)
	if s.logger != nil {
		s.logger.LogAttrs(ctx, slog.LevelInfo, "codex_cache", record.attrs(probe, w.usage.tokens)...)
	}
}

// agentHeader returns Claude Code's subagent identifier, or "" for the main
// chain or an ambiguous header.
func agentHeader(header http.Header) string {
	values := header.Values(agentIDHeader)
	if len(values) != 1 || len(values[0]) > maxAgentIDSize || strings.ContainsFunc(values[0], func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return ""
	}
	return values[0]
}
