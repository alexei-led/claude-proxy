package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"hash/maphash"
	"log/slog"
	"net/http"
	"slices"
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
	diagMaxItems   = 50_000 // bounds the memory of one remembered request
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

// inputKind classifies an input item from a fixed list, so the log never
// echoes a client-chosen role or type.
type inputKind uint8

const (
	kindOther inputKind = iota
	kindUser
	kindAssistant
	kindDeveloper
	kindSystem
	kindCall
	kindToolOutput
	kindReasoning
	kindInvalid
)

const (
	labelOther    = "other"
	itemCall      = "function_call"
	itemReasoning = "reasoning"
)

var inputKindNames = [...]string{labelOther, "message:user", "message:assistant", "message:developer", "message:system",
	itemCall, "function_call_output", itemReasoning, "invalid"}

func (k inputKind) String() string { return inputKindNames[k] }

// Logged settings come from fixed lists too.
var (
	diagEfforts = map[string]bool{"none": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true}
	diagTiers   = map[string]bool{"auto": true, "default": true, "flex": true, "priority": true, "scale": true}
)

func knownLabel(known map[string]bool, value string) string {
	if value == "" || known[value] {
		return value
	}
	return labelOther
}

type cacheShape struct {
	model, effort, tier         string
	tools, format, instructions uint64
	items                       []uint64
	kinds                       []inputKind
}

// cacheProbe is one request's shape, measured before it is sent.
type cacheProbe struct {
	chain    string // opaque: derived from the relay cache key, never a session ID
	subagent bool
	count    int // input items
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
	if json.Unmarshal(converted, &request) != nil || len(request.Input) > diagMaxItems {
		return nil
	}
	probe := &cacheProbe{subagent: agentID != "", count: len(request.Input)}
	shape := &probe.shape
	shape.model, shape.tier = boundedLabel(request.Model), knownLabel(diagTiers, request.Tier)
	shape.effort = knownLabel(diagEfforts, request.Reasoning.Effort)
	if cacheKey == "" {
		return probe // nothing to compare with
	}
	sum := sha256.Sum256([]byte(cacheKey + "\x00" + agentID))
	probe.chain = hex.EncodeToString(sum[:4])
	shape.tools = d.hash(request.Tools, request.ToolChoice, request.Parallel)
	shape.format = d.hash(request.Text)
	shape.instructions = d.hash(request.Instructions)
	shape.items = make([]uint64, len(request.Input))
	shape.kinds = make([]inputKind, len(request.Input))
	for i, item := range request.Input {
		shape.items[i] = d.hash(item)
		shape.kinds[i] = kindOf(item)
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

func kindOf(item []byte) inputKind {
	var head struct {
		Type string `json:"type"`
		Role string `json:"role"`
	}
	if json.Unmarshal(item, &head) != nil {
		return kindInvalid
	}
	switch head.Type {
	case responseMessage:
		switch head.Role {
		case roleUser:
			return kindUser
		case roleAssistant:
			return kindAssistant
		case "developer":
			return kindDeveloper
		case "system":
			return kindSystem
		}
	case itemCall:
		return kindCall
	case "function_call_output":
		return kindToolOutput
	case itemReasoning:
		return kindReasoning
	}
	return kindOther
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
	record := cacheRecord{items: probe.count, diffKind: "-", result: "n/a", cause: causeNoKey}
	if probe.chain == "" {
		return record
	}
	now := d.now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.prune(now)
	key := probe.chain + "\x00" + shape.model
	var prev *diagEntry
	if chain := d.chains[key]; chain != nil {
		// Prefer an entry this request extends in full, then the longest common
		// part, then the newest. An auxiliary request between two chain steps,
		// even one that repeats the whole history, must not hide the real
		// predecessor.
		best, bestFull := -1, false
		for i := range chain.recent {
			entry := &chain.recent[i]
			common := commonPrefix(entry.shape.items, shape.items)
			full := common == len(entry.shape.items)
			if full && !bestFull || full == bestFull && common >= best {
				prev, best, bestFull = entry, common, full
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
			record.diffKind = shape.kinds[record.common].String()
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

// prune drops expired entries and the chains they leave empty.
func (d *cacheDiagnostics) prune(now time.Time) {
	for key, chain := range d.chains {
		chain.recent = slices.DeleteFunc(chain.recent, func(entry diagEntry) bool { return now.Sub(entry.at) > diagMaxAge })
		if len(chain.recent) == 0 {
			delete(d.chains, key)
		}
	}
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

// countEndings counts the items from index from that end a message OpenAI can
// use as an implicit cache lookup boundary: a user message, the last tool
// response of a consecutive group, or the last developer message of the
// initial group.
func countEndings(kinds []inputKind, from int) int {
	initial := 0
	for initial < len(kinds) && kinds[initial] == kindDeveloper {
		initial++
	}
	count := 0
	for i := from; i < len(kinds); i++ {
		next := kindOther
		if i+1 < len(kinds) {
			next = kinds[i+1]
		}
		switch kinds[i] {
		case kindUser:
			count++
		case kindToolOutput:
			if next != kindToolOutput {
				count++
			}
		case kindDeveloper:
			if i == initial-1 {
				count++
			}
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

// probeCache measures a translated Codex request when diagnostics are on and
// the log keeps their records.
func (s *Server) probeCache(w *responseSummary, r *http.Request, converted []byte, cacheKey string, codex bool) {
	if s.cacheDiag != nil && codex && s.logger != nil && s.logger.Enabled(r.Context(), slog.LevelInfo) {
		w.cacheProbe = s.cacheDiag.probe(converted, cacheKey, agentHeader(r.Header))
	}
}

// logCacheDiagnostics records one completed Codex request. Failed and
// interrupted requests are neither compared nor remembered. An interrupted
// request can still leave an upstream cache entry; the next record is then
// compared with the request before it.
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
