package relay

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"time"
)

// A return mark lets a Claude model reuse its own cache entry after the main
// chain has run on other models. Anthropic looks back at most 20 positions
// from each breakpoint, so after about six steps elsewhere the newest
// breakpoint can no longer reach the entry the model wrote before it left.
// The relay remembers the block that carried the last message breakpoint of
// each model and, when the chain comes back, marks that block again.
const (
	maxBreakpoints  = 4
	agentIDHeader   = "X-Claude-Code-Agent-Id"
	markSessions    = 256
	ttlShort        = 5 * time.Minute
	ttlLong         = time.Hour
	claudeModelStem = "claude-"
)

type markPoint struct {
	message, block int
	digest         [32]byte // block content without its cache_control
	ttl            time.Duration
	at             time.Time
}

type markSession struct {
	lastModel string
	points    map[string]markPoint
	used      time.Time
}

type returnMarks struct {
	mu       sync.Mutex
	sessions map[string]*markSession
	now      func() time.Time
}

func newReturnMarks() *returnMarks {
	return &returnMarks{sessions: make(map[string]*markSession), now: time.Now}
}

// pendingMark is the state one request leaves once it succeeds.
type pendingMark struct {
	session, model string
	point          *markPoint
	added          bool
}

type cacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl"`
}

// breakpoint is one cache_control in prompt order: tools, system, messages.
type breakpoint struct {
	message, block int // -1 outside messages
	ttl            time.Duration
}

type markRequest struct {
	CacheControl *cacheControl `json:"cache_control"`
	Tools        []struct {
		CacheControl *cacheControl `json:"cache_control"`
	} `json:"tools"`
	System   json.RawMessage `json:"system"`
	Messages []struct {
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

func ttlOf(control *cacheControl) (time.Duration, bool) {
	if control == nil || control.Type != "ephemeral" {
		return 0, false
	}
	switch control.TTL {
	case "", "5m":
		return ttlShort, true
	case "1h":
		return ttlLong, true
	}
	return 0, false
}

// mark applies a return mark to a main-chain Claude request when it can, and
// returns the body to send and the state to keep if the request succeeds.
func (m *returnMarks) mark(body []byte, model string, metadata json.RawMessage, header http.Header) ([]byte, *pendingMark) {
	if !strings.HasPrefix(model, claudeModelStem) || len(header.Values(agentIDHeader)) > 0 {
		return body, nil
	}
	session := cacheString([]byte(cacheString(metadata, "user_id")), "session_id")
	if strings.TrimSpace(session) == "" {
		return body, nil
	}
	var request markRequest
	if json.Unmarshal(body, &request) != nil {
		return body, nil
	}
	contents := make([][]json.RawMessage, len(request.Messages))
	for i, message := range request.Messages {
		// String content carries no breakpoint and cannot take one in place.
		_ = json.Unmarshal(message.Content, &contents[i])
	}
	points, ok := breakpoints(request, contents)
	pending := &pendingMark{session: session, model: model}
	if !ok {
		return body, pending
	}
	for _, point := range points {
		if point.message >= 0 && point.message < len(contents) {
			digest, _ := blockDigest(contents[point.message][point.block])
			// An entry's lifetime counts from the start of the request that wrote it.
			pending.point = &markPoint{message: point.message, block: point.block, digest: digest, ttl: point.ttl, at: m.now()}
		}
	}
	target, found := m.returning(session, model)
	if !found || len(points) >= maxBreakpoints || target.message >= len(contents) || target.block >= len(contents[target.message]) {
		return body, pending
	}
	block := contents[target.message][target.block]
	digest, marked := blockDigest(block)
	if marked || digest != target.digest || !ttlOrderHolds(points, target) {
		return body, pending
	}
	edited, changed := markAt(body, target)
	if !changed {
		return body, pending
	}
	pending.added = true
	return edited, pending
}

// breakpoints lists every cache_control in prompt order. ok is false when the
// request already uses a form the relay does not count, such as a breakpoint
// inside tool result content, or an invalid TTL.
func breakpoints(request markRequest, contents [][]json.RawMessage) ([]breakpoint, bool) {
	var points []breakpoint
	add := func(control *cacheControl, message, block int) bool {
		if control == nil {
			return true
		}
		ttl, ok := ttlOf(control)
		points = append(points, breakpoint{message: message, block: block, ttl: ttl})
		return ok
	}
	for _, tool := range request.Tools {
		if !add(tool.CacheControl, -1, -1) {
			return nil, false
		}
	}
	var system []struct {
		CacheControl *cacheControl `json:"cache_control"`
	}
	if len(request.System) > 0 && request.System[0] == '[' {
		if json.Unmarshal(request.System, &system) != nil {
			return nil, false
		}
	}
	for _, block := range system {
		if !add(block.CacheControl, -1, -1) {
			return nil, false
		}
	}
	for i, blocks := range contents {
		for j, raw := range blocks {
			var block struct {
				CacheControl *cacheControl   `json:"cache_control"`
				Content      json.RawMessage `json:"content"`
			}
			if json.Unmarshal(raw, &block) != nil || bytes.Contains(block.Content, []byte(`"cache_control"`)) {
				return nil, false
			}
			if !add(block.CacheControl, i, j) {
				return nil, false
			}
		}
	}
	// Automatic caching takes a slot at the last block.
	if !add(request.CacheControl, len(contents), 0) {
		return nil, false
	}
	return points, true
}

// ttlOrderHolds checks that the new breakpoint keeps longer lifetimes before
// shorter ones, as the API requires.
func ttlOrderHolds(points []breakpoint, target markPoint) bool {
	for _, point := range points {
		before := point.message < target.message || (point.message == target.message && point.block < target.block)
		if before && point.ttl < target.ttl || !before && point.ttl > target.ttl {
			return false
		}
	}
	return true
}

// blockDigest hashes a block without its cache_control, so the same content
// matches whether or not Claude Code marked it in that request.
func blockDigest(raw json.RawMessage) ([32]byte, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil {
		return [32]byte{}, false
	}
	_, marked := fields["cache_control"]
	delete(fields, "cache_control")
	canonical, _ := json.Marshal(fields)
	return sha256.Sum256(canonical), marked
}

func markAt(body []byte, target markPoint) ([]byte, bool) {
	control := `{"type":"ephemeral"}`
	if target.ttl == ttlLong {
		control = `{"type":"ephemeral","ttl":"1h"}`
	}
	return editHistoryField(body, "messages", func(messages json.RawMessage) (json.RawMessage, bool) {
		return editIndex(messages, target.message, func(message json.RawMessage) (json.RawMessage, bool) {
			return editHistoryField(message, "content", func(content json.RawMessage) (json.RawMessage, bool) {
				return editIndex(content, target.block, func(block json.RawMessage) (json.RawMessage, bool) {
					fields, ok := objectMembers(block)
					if !ok {
						return block, false
					}
					return encodeObject(append(fields, member{key: "cache_control", value: json.RawMessage(control)})), true
				})
			})
		})
	})
}

// editIndex edits one array element and keeps every other element's bytes.
func editIndex(raw json.RawMessage, index int, edit historyEdit) (json.RawMessage, bool) {
	position := -1
	return editHistoryList(raw, func(item json.RawMessage) (json.RawMessage, bool) {
		position++
		if position != index {
			return item, false
		}
		return edit(item)
	})
}

// returning reports the remembered point of model when the session's previous
// main-chain request used another model and the entry can still be alive.
func (m *returnMarks) returning(session, model string) (markPoint, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.sessions[session]
	if state == nil || state.lastModel == model {
		return markPoint{}, false
	}
	point, ok := state.points[model]
	if !ok || m.now().Sub(point.at) >= point.ttl {
		return markPoint{}, false
	}
	return point, true
}

// commit records a successful request: it is now the session's latest model,
// and its last message breakpoint is where that model's cache entry ends.
func (m *returnMarks) commit(pending *pendingMark) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	state := m.sessions[pending.session]
	if state == nil {
		if len(m.sessions) >= markSessions {
			m.evict(now)
		}
		state = &markSession{points: make(map[string]markPoint)}
		m.sessions[pending.session] = state
	}
	state.lastModel, state.used = pending.model, now
	if pending.point != nil {
		state.points[pending.model] = *pending.point
	}
}

// evict drops sessions whose entries have all expired, or else the least
// recently used one.
func (m *returnMarks) evict(now time.Time) {
	oldest := ""
	for name, state := range m.sessions {
		if now.Sub(state.used) >= ttlLong {
			delete(m.sessions, name)
			continue
		}
		if oldest == "" || state.used.Before(m.sessions[oldest].used) {
			oldest = name
		}
	}
	if len(m.sessions) >= markSessions && oldest != "" {
		delete(m.sessions, oldest)
	}
}
