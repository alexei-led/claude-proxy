package relay

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// Thinking signatures are opaque and provider-specific. Namespace only blocks
// produced by this adapter, so native providers never receive Codex reasoning
// or a synthetic CLIProxyAPI commentary marker. Claude Code retains the tagged
// block in its own history, allowing a later GPT turn to recover the original.
const planSignaturePrefix = "claude-proxy:codex:v1:"

type historyEdit func(json.RawMessage) (json.RawMessage, bool)

func editHistoryField(raw json.RawMessage, key string, edit historyEdit) (json.RawMessage, bool) {
	fields, ok := objectMembers(raw)
	if !ok {
		return raw, false
	}
	changed := false
	for i, field := range fields {
		if field.key == key {
			if updated, didEdit := edit(field.value); didEdit {
				fields[i].value = updated
				changed = true
			}
		}
	}
	if !changed {
		return raw, false
	}
	return encodeObject(fields), true
}

// A nil replacement removes an array element. Kept elements retain their
// original bytes, including tool arguments, caller text and native signatures.
func editHistoryList(raw json.RawMessage, edit historyEdit) (json.RawMessage, bool) {
	var list []json.RawMessage
	if json.Unmarshal(raw, &list) != nil {
		return raw, false
	}
	kept := list[:0]
	changed := false
	for _, item := range list {
		next, didEdit := edit(item)
		changed = changed || didEdit
		if next != nil {
			kept = append(kept, next)
		}
	}
	if !changed {
		return raw, false
	}
	var out bytes.Buffer
	out.WriteByte('[')
	for i, item := range kept {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(item)
	}
	out.WriteByte(']')
	return out.Bytes(), true
}

type historyBlock struct {
	Type      string `json:"type"`
	Signature string `json:"signature"`
}

func signBlock(raw json.RawMessage, wantType string) (json.RawMessage, bool) {
	var block historyBlock
	if json.Unmarshal(raw, &block) != nil || block.Type != wantType {
		return raw, false
	}
	fields, ok := objectMembers(raw)
	if !ok {
		return raw, false
	}
	tag, _ := json.Marshal(planSignaturePrefix + block.Signature)
	for i, field := range fields {
		if field.key == "signature" {
			fields[i].value = tag
			return encodeObject(fields), true
		}
	}
	return encodeObject(append(fields, member{key: "signature", value: tag})), true
}

func markPlanJSON(out []byte) []byte {
	updated, _ := editHistoryField(out, "content", func(content json.RawMessage) (json.RawMessage, bool) {
		return editHistoryList(content, func(block json.RawMessage) (json.RawMessage, bool) { return signBlock(block, "thinking") })
	})
	return updated
}

func planInputHistory(body []byte) []byte  { return rewritePlanHistory(body, false) }
func nativePlanHistory(body []byte) []byte { return rewritePlanHistory(body, true) }

func rewritePlanHistory(body []byte, native bool) []byte {
	// Most requests have no wrapped signature. Escaped Unicode may represent
	// the prefix, so take the structural path for that uncommon encoding too.
	if !bytes.Contains(body, []byte(planSignaturePrefix)) && !bytes.Contains(body, []byte(`\u`)) {
		return body
	}
	edited, _ := editHistoryField(body, "messages", func(raw json.RawMessage) (json.RawMessage, bool) {
		return editHistoryList(raw, func(message json.RawMessage) (json.RawMessage, bool) { return editPlanMessage(message, native) })
	})
	return edited
}

func editPlanMessage(message json.RawMessage, native bool) (json.RawMessage, bool) {
	var kind struct {
		Role string `json:"role"`
	}
	if json.Unmarshal(message, &kind) != nil || kind.Role != "assistant" {
		return message, false
	}
	var empty bool
	next, changed := editHistoryField(message, "content", func(content json.RawMessage) (json.RawMessage, bool) {
		blocks, modified := editHistoryList(content, func(raw json.RawMessage) (json.RawMessage, bool) { return editReplayBlock(raw, native) })
		empty = modified && bytes.Equal(blocks, []byte("[]"))
		return blocks, modified
	})
	if empty {
		return nil, true
	}
	return next, changed
}

func editReplayBlock(raw json.RawMessage, native bool) (json.RawMessage, bool) {
	var block historyBlock
	if json.Unmarshal(raw, &block) != nil || block.Type != "thinking" {
		return raw, false
	}
	sig, ok := strings.CutPrefix(block.Signature, planSignaturePrefix)
	if !ok {
		return raw, false
	}
	if native {
		return nil, true
	}
	return editHistoryField(raw, "signature", func(json.RawMessage) (json.RawMessage, bool) {
		value, _ := json.Marshal(sig)
		return value, true
	})
}

// The pinned translator emits complete LF-separated Anthropic SSE events and
// serializes content blocks. Some reasoning summaries have no upstream
// signature. Mark those before their block closes, too.
type planStreamHistory struct {
	unsigned bool
}

func (h *planStreamHistory) mark(chunk []byte) []byte {
	if !bytes.Contains(chunk, []byte("content_block_")) {
		return chunk
	}
	var out bytes.Buffer
	for frame := range bytes.SplitAfterSeq(chunk, []byte("\n\n")) {
		name, data, ok := bytes.Cut(frame, []byte("\ndata: "))
		if ok {
			switch string(name) {
			case "event: content_block_start":
				var e struct {
					Block historyBlock `json:"content_block"`
				}
				h.unsigned = json.Unmarshal(data, &e) == nil && e.Block.Type == "thinking"
			case "event: content_block_delta":
				if bytes.Contains(data, []byte("signature_delta")) {
					signed, edited := editHistoryField(bytes.TrimSpace(data), "delta", func(raw json.RawMessage) (json.RawMessage, bool) { return signBlock(raw, "signature_delta") })
					if edited {
						h.unsigned = false
						out.Write(name)
						out.WriteString("\ndata: ")
						out.Write(signed)
						out.WriteString("\n\n")
						continue
					}
				}
			case "event: content_block_stop":
				if h.unsigned {
					var e struct {
						Index int `json:"index"`
					}
					if json.Unmarshal(data, &e) == nil {
						_, _ = fmt.Fprintf(&out, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":%d,\"delta\":{\"type\":\"signature_delta\",\"signature\":%q}}\n\n", e.Index, planSignaturePrefix)
					}
					h.unsigned = false
				}
			}
		}
		out.Write(frame)
	}
	return out.Bytes()
}
