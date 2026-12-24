package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
)

const (
	maxReviewResponse     = 4 << 20
	maxReviewFrame        = 1 << 20
	maxReviewBlocks       = 256
	safeguardResultsField = "safeguard_results"
	toolUse               = "tool_use"
)

type safeguardTransport struct{ base http.RoundTripper }

func (t safeguardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	response, err := t.base.RoundTrip(req)
	if err != nil {
		return response, err
	}
	summary, _ := req.Context().Value(summaryKey{}).(*responseSummary)
	if summary == nil || summary.review == nil || response.StatusCode >= http.StatusBadRequest {
		return response, nil
	}
	if response.StatusCode != http.StatusOK {
		_ = response.Body.Close()
		return nil, errSafeguardProtocol
	}
	if err := reviewResponse(req.Context(), response, summary.review); err != nil {
		_ = response.Body.Close()
		return nil, err
	}
	return response, nil
}

func reviewResponse(ctx context.Context, response *http.Response, review *safeguardReview) error {
	media, _, err := mime.ParseMediaType(response.Header.Get("Content-Type"))
	if err != nil || len(response.Header.Values("Content-Encoding")) > 0 {
		return errSafeguardProtocol
	}
	switch media {
	case mediaJSON:
		raw, err := io.ReadAll(io.LimitReader(response.Body, maxReviewResponse+1))
		if err != nil {
			return err
		}
		if len(raw) > maxReviewResponse {
			return errSafeguardProtocol
		}
		// Release the generation connection before making a classifier call.
		_ = response.Body.Close()
		out, err := review.message(ctx, raw, false)
		if err != nil {
			return err
		}
		response.Body = io.NopCloser(bytes.NewReader(out))
	case mediaSSE:
		scanner := bufio.NewScanner(response.Body)
		scanner.Buffer(make([]byte, 4096), maxReviewFrame)
		response.Body = &reviewedBody{ReadCloser: response.Body, scanner: scanner, ctx: ctx, stream: review.stream()}
	default:
		return errSafeguardProtocol
	}
	response.ContentLength = -1
	for _, key := range []string{"Content-Length", "Digest", "Content-Digest", "Content-Md5", "Etag"} {
		response.Header.Del(key)
	}
	return nil
}

type reviewContentBlock struct {
	Type  string          `json:"type"`
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

func (r *safeguardReview) message(ctx context.Context, raw []byte, incomplete bool) ([]byte, error) {
	var message struct {
		Type    string               `json:"type"`
		Content []reviewContentBlock `json:"content"`
		Stop    string               `json:"stop_reason"`
	}
	if jsonv2.Unmarshal(raw, &message) != nil || message.Type != responseMessage || message.Stop == "" || len(message.Content) > maxReviewBlocks {
		return nil, errSafeguardProtocol
	}
	var calls []reviewCall
	for i, block := range message.Content {
		if block.Type == toolUse {
			calls = append(calls, reviewCall{ID: block.ID, Name: block.Name, Input: block.Input,
				incomplete: incomplete || i == len(message.Content)-1 && truncatedTurn(message.Stop)})
		}
	}
	var fields map[string]json.RawMessage
	if jsonv2.Unmarshal(raw, &fields) != nil {
		return nil, errSafeguardProtocol
	}
	fields[safeguardResultsField], _ = json.Marshal(r.results(ctx, calls))
	return json.Marshal(fields)
}

func truncatedTurn(reason string) bool {
	return reason == "max_tokens" || reason == "model_context_window_exceeded"
}

type reviewedBody struct {
	io.ReadCloser
	scanner *bufio.Scanner
	ctx     context.Context
	stream  *reviewedStream
	pending []byte
}

func (b *reviewedBody) Read(out []byte) (int, error) {
	for len(b.pending) == 0 {
		if b.stream.finished {
			return 0, io.EOF
		}
		frame, err := readReviewFrame(b.scanner)
		if err == nil {
			b.pending, err = b.stream.frame(b.ctx, frame)
		}
		if err != nil {
			if errors.Is(err, errSafeguardProtocol) && b.ctx.Err() == nil {
				b.stream.review.failure = reviewInvalidProtocol
			}
			return 0, err
		}
	}
	n := copy(out, b.pending)
	b.pending = b.pending[n:]
	return n, nil
}

func readReviewFrame(scanner *bufio.Scanner) ([]byte, error) {
	var frame bytes.Buffer
	for scanner.Scan() {
		line := scanner.Bytes()
		if frame.Len()+len(line)+1 > maxReviewFrame {
			return nil, errSafeguardProtocol
		}
		frame.Write(line)
		frame.WriteByte('\n')
		if len(line) == 0 {
			return frame.Bytes(), nil
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, io.ErrUnexpectedEOF
}

type reviewedStream struct {
	review            *safeguardReview
	active            map[int]reviewBlockState
	nextIndex         int
	calls             []*streamedReviewCall
	lastIndex         int
	argBytes          int
	stop              string
	incomplete        bool
	finalDelta        map[string]json.RawMessage
	started, finished bool
}

type reviewBlockState struct {
	local      *streamedReviewCall
	serverTool bool
}

type streamedReviewCall struct {
	index   int
	call    reviewCall
	partial []byte
	delta   bool
}

func (r *safeguardReview) stream() *reviewedStream {
	return &reviewedStream{review: r, active: make(map[int]reviewBlockState)}
}

func (s *reviewedStream) complete() error {
	if s != nil && !s.finished {
		return errSafeguardProtocol
	}
	return nil
}

func (s *reviewedStream) chunk(ctx context.Context, raw []byte) ([]byte, error) {
	var out bytes.Buffer
	for frame := range bytes.SplitAfterSeq(raw, []byte("\n\n")) {
		if len(frame) == 0 {
			continue
		}
		if !bytes.HasSuffix(frame, []byte("\n\n")) || len(frame) > maxReviewFrame {
			return nil, errSafeguardProtocol
		}
		next, err := s.frame(ctx, frame)
		if err != nil {
			return nil, err
		}
		out.Write(next)
	}
	return out.Bytes(), nil
}

func (s *reviewedStream) frame(ctx context.Context, frame []byte) ([]byte, error) {
	name, data, err := reviewFrameData(frame)
	if err != nil || s.finished {
		return nil, errSafeguardProtocol
	}
	if len(data) == 0 && name == "" {
		return frame, nil
	} // comment/keepalive
	var event struct {
		Type    string                     `json:"type"`
		Index   *int                       `json:"index"`
		Block   reviewContentBlock         `json:"content_block"`
		Message map[string]json.RawMessage `json:"message"`
		Delta   map[string]json.RawMessage `json:"delta"`
		Results json.RawMessage            `json:"safeguard_results"`
	}
	if jsonv2.Unmarshal(data, &event) != nil || event.Type == "" || name != event.Type {
		return nil, errSafeguardProtocol
	}
	// Only this relay may supply a verdict on a locally reviewed stream.
	if event.Results != nil || event.Message[safeguardResultsField] != nil || event.Delta[safeguardResultsField] != nil {
		return nil, errSafeguardProtocol
	}
	switch event.Type {
	case "ping":
		return frame, nil
	case eventError:
		s.finished = true
		return frame, nil
	case eventMessageStart:
		var initial []json.RawMessage
		if s.started || jsonv2.Unmarshal(event.Message["content"], &initial) != nil || initial == nil || len(initial) != 0 {
			return nil, errSafeguardProtocol
		}
		s.started = true
	case "content_block_start", "content_block_delta", "content_block_stop":
		if !s.started || s.finalDelta != nil || event.Index == nil ||
			!s.blockEvent(event.Type, *event.Index, event.Block, event.Delta) {
			return nil, errSafeguardProtocol
		}
	case eventMessageDelta:
		return s.messageDelta(frame, data, event.Delta)
	case "message_stop":
		return s.end(ctx, frame)
	default:
		// Unknown event semantics could introduce an action or modify an
		// existing one without the classifier seeing it.
		return nil, errSafeguardProtocol
	}
	return frame, nil
}

func reviewFrameData(frame []byte) (string, []byte, error) {
	var name string
	var data []byte
	for line := range bytes.SplitSeq(frame, []byte("\n")) {
		// ScanLines normalizes CRLF but leaves other CR bytes inside a line.
		// Never relay bytes that downstream SSE decoders may split differently.
		if bytes.ContainsRune(line, '\r') || bytes.HasPrefix(line, []byte("\xef\xbb\xbf")) {
			return "", nil, errSafeguardProtocol
		}
		field, value, _ := bytes.Cut(line, []byte(":"))
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(field) {
		case "event":
			if name != "" {
				return "", nil, errSafeguardProtocol
			}
			name = string(value)
		case "data":
			data = append(data, value...)
			data = append(data, '\n')
		}
	}
	return name, data, nil
}

func (s *reviewedStream) blockEvent(kind string, index int, block reviewContentBlock, delta map[string]json.RawMessage) bool {
	if index < 0 || index >= maxReviewBlocks {
		return false
	}
	current, exists := s.active[index]
	switch kind {
	case "content_block_start":
		if index != s.nextIndex || block.Type == "" {
			return false
		}
		s.nextIndex++
		s.lastIndex = index
		current.serverTool = block.Type == "server_tool_use"
		if block.Type == toolUse {
			current.local = &streamedReviewCall{index: index, call: reviewCall{ID: block.ID, Name: block.Name}}
			s.appendArgs(current.local, block.Input, false)
			s.calls = append(s.calls, current.local)
		}
		s.active[index] = current
	case "content_block_delta":
		if !exists {
			return false
		}
		var deltaType string
		if json.Unmarshal(delta["type"], &deltaType) != nil {
			return false
		}
		if deltaType == "input_json_delta" {
			var part string
			if (current.local == nil && !current.serverTool) || jsonv2.Unmarshal(delta["partial_json"], &part) != nil ||
				bytes.Equal(bytes.TrimSpace(delta["partial_json"]), []byte("null")) {
				return false
			}
			// The generation provider already ran server-side tools. Their
			// arguments do not belong to the client's proposed-call batch.
			if current.local != nil {
				s.appendArgs(current.local, []byte(part), true)
			}
		} else if current.local != nil {
			return false
		}
	case "content_block_stop":
		if !exists {
			return false
		}
		delete(s.active, index)
	}
	return true
}

func (s *reviewedStream) appendArgs(current *streamedReviewCall, data []byte, partial bool) {
	if current.call.incomplete || partial && len(data) == 0 {
		return
	}
	if partial && !current.delta {
		// An input_json_delta fills an empty placeholder. Refuse to classify
		// ambiguous combinations of an initial input and later deltas.
		var placeholder map[string]json.RawMessage
		if jsonv2.Unmarshal(current.call.Input, &placeholder) != nil || placeholder == nil || len(placeholder) != 0 {
			current.call.incomplete = true
			return
		}
		current.delta = true
	}
	if len(data) > maxReviewArgs-s.argBytes {
		current.call.incomplete = true
		return
	}
	s.argBytes += len(data)
	if partial {
		current.partial = append(current.partial, data...)
	} else {
		current.call.Input = data
	}
}

func (s *reviewedStream) messageDelta(frame, data []byte, delta map[string]json.RawMessage) ([]byte, error) {
	if !s.started || len(s.active) != 0 || delta == nil {
		return nil, errSafeguardProtocol
	}
	var reason string
	if raw := delta["stop_reason"]; raw != nil && json.Unmarshal(raw, &reason) != nil {
		return nil, errSafeguardProtocol
	}
	if reason == "" && s.finalDelta == nil {
		return frame, nil
	}
	var previous []byte
	if s.finalDelta != nil {
		if reason != "" {
			return nil, errSafeguardProtocol
		}
		previous = encodeReviewDelta(s.finalDelta)
	}
	if reason != "" {
		s.stop = reason
	}
	s.finalDelta = nil
	if jsonv2.Unmarshal(data, &s.finalDelta) != nil {
		return nil, errSafeguardProtocol
	}
	return previous, nil
}

func (s *reviewedStream) end(ctx context.Context, frame []byte) ([]byte, error) {
	if s.finalDelta == nil || len(s.active) != 0 {
		return nil, errSafeguardProtocol
	}
	calls := make([]reviewCall, 0, len(s.calls))
	for _, item := range s.calls {
		call := item.call
		if item.delta {
			call.Input = item.partial
		}
		call.incomplete = call.incomplete || s.incomplete || (item.index == s.lastIndex && truncatedTurn(s.stop))
		calls = append(calls, call)
	}
	var delta map[string]json.RawMessage
	if jsonv2.Unmarshal(s.finalDelta["delta"], &delta) != nil || delta == nil {
		return nil, errSafeguardProtocol
	}
	delta[safeguardResultsField], _ = json.Marshal(s.review.results(ctx, calls))
	s.finalDelta["delta"], _ = json.Marshal(delta)
	s.finished = true
	return append(encodeReviewDelta(s.finalDelta), frame...), nil
}

func encodeReviewDelta(fields map[string]json.RawMessage) []byte {
	data, _ := json.Marshal(fields)
	return append(append([]byte("event: "+eventMessageDelta+"\ndata: "), data...), '\n', '\n')
}
