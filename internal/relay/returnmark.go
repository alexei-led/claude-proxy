package relay

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"slices"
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
	lookbackBlocks  = 20
	markSessions    = 256
	ttlShort        = 5 * time.Minute
	ttlLong         = time.Hour
	claudeModelStem = "claude-"
	cacheControlKey = "cache_control"
)

type markPoint struct {
	message, block int
	prefix         [32]byte // tools, system and messages up to the block, without breakpoints
	ttl            time.Duration
	at             time.Time
}

type markSession struct {
	lastModel string
	points    map[string][]markPoint // per model: message breakpoints of its last request
	used      time.Time
}

// sessionKey bounds the memory a client-chosen session ID can take.
type sessionKey [32]byte

type returnMarks struct {
	mu       sync.Mutex
	sessions map[sessionKey]*markSession
	now      func() time.Time
}

func newReturnMarks() *returnMarks {
	return &returnMarks{sessions: make(map[sessionKey]*markSession), now: time.Now}
}

// pendingMark is the state one main-chain request leaves once it succeeds.
type pendingMark struct {
	session sessionKey
	model   string
	points  []markPoint // nil keeps the model's earlier points
	added   bool
}

// breakpoint is one cache_control in prompt order: tools, system, messages.
type breakpoint struct {
	message, block int // -1 before messages
	ttl            time.Duration
}

// markPrompt is the parsed prompt: each part without its cache_control, in
// prompt order, and the breakpoints found.
type markPrompt struct {
	head     [][]byte   // tools, then system
	roles    []string   // per message
	contents [][][]byte // per message, per block; nil for string content
	texts    [][]byte   // per message: string content
	points   []breakpoint
}

// track starts the state of a main-chain Messages request on any model and
// route, so that a return from a GPT model counts as a return too.
func (m *returnMarks) track(model string, metadata json.RawMessage, header http.Header) *pendingMark {
	if len(header.Values(agentIDHeader)) > 0 {
		return nil
	}
	session := cacheString([]byte(cacheString(metadata, "user_id")), "session_id")
	if strings.TrimSpace(session) == "" {
		return nil
	}
	return &pendingMark{session: sha256.Sum256([]byte(session)), model: model}
}

// apply records where a Claude request's cache entry ends and adds a return
// mark when the request comes back from another model.
func (m *returnMarks) apply(body []byte, pending *pendingMark) []byte {
	if pending == nil || !strings.HasPrefix(pending.model, claudeModelStem) {
		return body
	}
	prompt, ok := parseMarkPrompt(body)
	// Every breakpoint must be one the relay counted: a nested one, such as
	// inside tool result or document content, would make a mark the fifth.
	if !ok || bytes.Count(body, []byte(`"`+cacheControlKey+`"`)) != len(prompt.points) {
		return body
	}
	last := -1
	var own []breakpoint
	for i, point := range prompt.points {
		if point.message >= 0 && point.message < len(prompt.roles) {
			last = i
			own = append(own, point)
		}
	}
	if last < 0 {
		return body
	}
	latest := prompt.points[last]
	now := m.now()
	digests := prompt.digests(own)
	pending.points = make([]markPoint, len(own))
	for i, point := range own {
		// An entry's lifetime counts from the start of the request that wrote it.
		pending.points[i] = markPoint{message: point.message, block: point.block, prefix: digests[i], ttl: point.ttl, at: now}
	}

	target, found := prompt.target(m.returning(pending.session, pending.model))
	if !found {
		return body
	}
	// Claude Code gives every breakpoint of a request the same TTL; the mark
	// takes it, so the order rule holds.
	add := breakpoint{message: target.message, block: target.block, ttl: latest.ttl}
	kept, drop := prompt.points, -1
	if len(kept) >= maxBreakpoints {
		drop = spareBreakpoint(kept, last, target)
		if drop < 0 {
			return body
		}
		kept = slices.Delete(slices.Clone(kept), drop, drop+1)
	}
	if len(kept) >= maxBreakpoints || !ttlOrderHolds(kept, add) {
		return body
	}
	edited, changed := editBlock(body, add.message, add.block, func(fields []member) []member {
		return append(fields, member{key: cacheControlKey, value: controlFor(add.ttl)})
	})
	if changed && drop >= 0 {
		removed := prompt.points[drop]
		edited, changed = editBlock(edited, removed.message, removed.block, func(fields []member) []member {
			return slices.DeleteFunc(fields, func(field member) bool { return field.key == cacheControlKey })
		})
	}
	if !changed {
		return body
	}
	pending.added = true
	// Remember the breakpoints as sent: the next return falls back to these,
	// and only they have cache entries.
	if drop >= 0 {
		removed := prompt.points[drop]
		pending.points = slices.DeleteFunc(pending.points, func(point markPoint) bool {
			return point.message == removed.message && point.block == removed.block
		})
	}
	later := slices.IndexFunc(pending.points, func(point markPoint) bool {
		return point.message > add.message || point.message == add.message && point.block > add.block
	})
	if later < 0 {
		later = len(pending.points)
	}
	pending.points = slices.Insert(pending.points, later,
		markPoint{message: add.message, block: add.block, prefix: target.prefix, ttl: add.ttl, at: now})
	return edited
}

// target picks the newest remembered point the prompt still repeats, so a
// block that only one request carried, such as an injected reminder, does not
// hide the one before it. found is false when no mark is needed or possible.
func (p markPrompt) target(points []markPoint) (markPoint, bool) {
	valid := slices.DeleteFunc(slices.Clone(points), func(point markPoint) bool {
		return point.message >= len(p.roles) || point.block >= len(p.contents[point.message])
	})
	blocks := make([]breakpoint, len(valid))
	for i, point := range valid {
		blocks[i] = breakpoint{message: point.message, block: point.block}
	}
	digests := p.digests(blocks)
	for i := len(valid) - 1; i >= 0; i-- {
		if digests[i] != valid[i].prefix {
			continue
		}
		// A breakpoint on the block or within the lookback already reads the entry.
		if p.marked(valid[i].message, valid[i].block) || p.reached(valid[i]) {
			return markPoint{}, false
		}
		return valid[i], true
	}
	return markPoint{}, false
}

// spareBreakpoint picks the breakpoint a full request gives up: the message
// breakpoint just before the newest one. Claude Code puts it on the previous
// step's tail, which only matters if the next step changes the newest message.
func spareBreakpoint(points []breakpoint, last int, target markPoint) int {
	if last < 1 {
		return -1
	}
	point := points[last-1]
	if point.message < target.message || point.message == target.message && point.block <= target.block {
		return -1
	}
	return last - 1
}

func parseMarkPrompt(body []byte) (markPrompt, bool) {
	var request struct {
		CacheControl json.RawMessage   `json:"cache_control"`
		Tools        []json.RawMessage `json:"tools"`
		System       json.RawMessage   `json:"system"`
		Messages     []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	var prompt markPrompt
	if json.Unmarshal(body, &request) != nil {
		return prompt, false
	}
	addBlock := func(raw json.RawMessage, message, block int) ([]byte, bool) {
		plain, control, ok := withoutControl(raw)
		if ok && control != nil {
			ttl, valid := ttlOf(control)
			prompt.points = append(prompt.points, breakpoint{message: message, block: block, ttl: ttl})
			ok = valid
		}
		return plain, ok
	}
	for _, tool := range request.Tools {
		plain, ok := addBlock(tool, -1, -1)
		if !ok {
			return prompt, false
		}
		prompt.head = append(prompt.head, plain)
	}
	if len(request.System) > 0 && request.System[0] == '[' {
		var system []json.RawMessage
		if json.Unmarshal(request.System, &system) != nil {
			return prompt, false
		}
		for _, block := range system {
			plain, ok := addBlock(block, -1, -1)
			if !ok {
				return prompt, false
			}
			prompt.head = append(prompt.head, plain)
		}
	} else {
		prompt.head = append(prompt.head, request.System)
	}
	prompt.roles = make([]string, len(request.Messages))
	prompt.contents = make([][][]byte, len(request.Messages))
	prompt.texts = make([][]byte, len(request.Messages))
	for i, message := range request.Messages {
		prompt.roles[i] = message.Role
		var blocks []json.RawMessage
		if len(message.Content) == 0 || message.Content[0] != '[' {
			// String content carries no breakpoint and cannot take one in place.
			prompt.texts[i] = message.Content
			continue
		}
		if json.Unmarshal(message.Content, &blocks) != nil {
			return prompt, false
		}
		prompt.contents[i] = make([][]byte, len(blocks))
		for j, block := range blocks {
			plain, ok := addBlock(block, i, j)
			if !ok {
				return prompt, false
			}
			prompt.contents[i][j] = plain
		}
	}
	if len(request.CacheControl) > 0 && !bytes.Equal(request.CacheControl, []byte("null")) {
		// Automatic caching takes a slot at the last block.
		var control cacheControl
		ttl, ok := ttlShort, json.Unmarshal(request.CacheControl, &control) == nil
		if ok {
			ttl, ok = ttlOf(&control)
		}
		if !ok {
			return prompt, false
		}
		prompt.points = append(prompt.points, breakpoint{message: len(request.Messages), ttl: ttl})
	}
	return prompt, true
}

type cacheControl struct {
	Type string `json:"type"`
	TTL  string `json:"ttl"`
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

func controlFor(ttl time.Duration) json.RawMessage {
	if ttl == ttlLong {
		return json.RawMessage(`{"type":"ephemeral","ttl":"1h"}`)
	}
	return json.RawMessage(`{"type":"ephemeral"}`)
}

// withoutControl returns a block's bytes without its cache_control member,
// as Claude Code sends the block when it carries no breakpoint.
func withoutControl(raw json.RawMessage) ([]byte, *cacheControl, bool) {
	if !bytes.Contains(raw, []byte(`"`+cacheControlKey+`"`)) {
		return raw, nil, true
	}
	fields, ok := objectMembers(raw)
	if !ok {
		return raw, nil, true
	}
	var control *cacheControl
	kept := fields[:0:0]
	for _, field := range fields {
		if field.key != cacheControlKey {
			kept = append(kept, field)
			continue
		}
		control = &cacheControl{}
		if json.Unmarshal(field.value, control) != nil {
			return raw, nil, false
		}
	}
	return encodeObject(kept), control, true
}

func (p markPrompt) marked(message, block int) bool {
	for _, point := range p.points {
		if point.message == message && point.block == block {
			return true
		}
	}
	return false
}

// digests hashes the prompt up to and including each given message block,
// without breakpoints, so a later request matches when it repeats that
// prefix. The blocks must be in prompt order; one pass covers them all.
func (p markPrompt) digests(blocks []breakpoint) [][32]byte {
	out := make([][32]byte, len(blocks))
	if len(blocks) == 0 {
		return out
	}
	sum := sha256.New()
	write := func(part []byte) {
		_ = binary.Write(sum, binary.BigEndian, uint64(len(part)))
		_, _ = sum.Write(part)
	}
	for _, part := range p.head {
		write(part)
	}
	next := 0
	for i := range p.roles {
		write([]byte(p.roles[i]))
		write(p.texts[i])
		for j, part := range p.contents[i] {
			write(part)
			for next < len(blocks) && blocks[next].message == i && blocks[next].block == j {
				sum.Sum(out[next][:0])
				next++
			}
			if next == len(blocks) {
				return out
			}
		}
	}
	return out
}

// reached reports whether a later breakpoint already looks back far enough to
// find the remembered block, as after a short visit to another model. Blocks
// overstate the API's distance, which counts a run of tool calls and results
// as one position, so a needed mark is never skipped.
func (p markPrompt) reached(target markPoint) bool {
	offsets := make([]int, len(p.roles)+1)
	for i, blocks := range p.contents {
		offsets[i+1] = offsets[i] + max(1, len(blocks)) // string content is one block
	}
	position := offsets[target.message] + target.block
	for _, point := range p.points {
		if point.message < 0 {
			continue
		}
		later := offsets[len(p.roles)] - 1 // automatic caching marks the last block
		if point.message < len(p.roles) {
			later = offsets[point.message] + point.block
		}
		if later > position && later-position < lookbackBlocks {
			return true
		}
	}
	return false
}

// ttlOrderHolds checks that the new breakpoint keeps longer lifetimes before
// shorter ones, as the API requires.
func ttlOrderHolds(points []breakpoint, add breakpoint) bool {
	for _, point := range points {
		before := point.message < add.message || (point.message == add.message && point.block < add.block)
		if before && point.ttl < add.ttl || !before && point.ttl > add.ttl {
			return false
		}
	}
	return true
}

// editBlock edits one message block's members and keeps every other byte.
func editBlock(body []byte, message, block int, edit func([]member) []member) ([]byte, bool) {
	return editHistoryField(body, "messages", func(messages json.RawMessage) (json.RawMessage, bool) {
		return editIndex(messages, message, func(raw json.RawMessage) (json.RawMessage, bool) {
			return editHistoryField(raw, "content", func(content json.RawMessage) (json.RawMessage, bool) {
				return editIndex(content, block, func(raw json.RawMessage) (json.RawMessage, bool) {
					fields, ok := objectMembers(raw)
					if !ok {
						return raw, false
					}
					return encodeObject(edit(fields)), true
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

// forget drops a model's point after the provider rejected a marked request,
// so one unforeseen API rule cannot fail every later request of the session.
func (m *returnMarks) forget(pending *pendingMark) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if state := m.sessions[pending.session]; state != nil {
		delete(state.points, pending.model)
	}
}

// returning lists the remembered points of model whose entries can still be
// alive, when the session's previous main-chain request used another model.
func (m *returnMarks) returning(session sessionKey, model string) []markPoint {
	m.mu.Lock()
	defer m.mu.Unlock()
	state := m.sessions[session]
	if state == nil || state.lastModel == model {
		return nil
	}
	now := m.now()
	var alive []markPoint
	for _, point := range state.points[model] {
		if now.Sub(point.at) < point.ttl {
			alive = append(alive, point)
		}
	}
	return alive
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
		state = &markSession{points: make(map[string][]markPoint)}
		m.sessions[pending.session] = state
	}
	state.lastModel, state.used = pending.model, now
	if pending.points != nil {
		state.points[pending.model] = pending.points
	}
}

// evict drops sessions whose entries have all expired, or else the least
// recently used one.
func (m *returnMarks) evict(now time.Time) {
	var oldest *sessionKey
	for name, state := range m.sessions {
		if now.Sub(state.used) >= ttlLong {
			delete(m.sessions, name)
			continue
		}
		if oldest == nil || state.used.Before(m.sessions[*oldest].used) {
			oldest = &name
		}
	}
	if len(m.sessions) >= markSessions && oldest != nil {
		delete(m.sessions, *oldest)
	}
}
