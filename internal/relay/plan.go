package relay

import (
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"

	"github.com/alexei-led/claude-proxy/internal/chatgpt"
)

// CLIProxyAPI retains tool arguments and deferred events across SSE frames. Bound
// the entire translated stream as well as the largest single upstream event.
const maxPlanStreamBytes = 2 * maxBodyBytes

// maxPlanErrorBytes bounds the part of an HTTP error body read for its code.
const maxPlanErrorBytes = 64 << 10

const (
	// Claude Code compacts the conversation when an error has this text.
	promptTooLongMessage = "Prompt is too long"
	planFailedMessage    = "ChatGPT plan request failed."
	codexSignInMessage   = "OpenAI rejected the Codex credential. Sign in again with codex login or pi. Claude Code /login does not fix this."
	planSignInMessage    = "OpenAI rejected the ChatGPT plan credential. Run claude-proxy codex-login. Claude Code /login does not fix this."
)

const (
	planCreated    = "response.created"
	planQueued     = "response.queued"
	planInProgress = "response.in_progress"
	planMetadata   = "response.metadata"
	planCompleted  = "response.completed"
	planIncomplete = "response.incomplete"
)

// planRequest constrains the converter output to fields accepted for plan usage.
func planRequest(ctx context.Context, model string, original []byte, cacheKey, serviceTier string) ([]byte, error) {
	env := builtin.Registry().TranslateRequestEnvelope(ctx, translator.FormatClaude, translator.FormatCodex, translator.RequestEnvelope{Model: model, Body: original, Stream: true})
	if env.Err != nil {
		return nil, env.Err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(env.Body, &fields); err != nil {
		return nil, err
	}
	for key := range fields {
		switch key {
		case "model", "input", "instructions", "tools", "tool_choice", "parallel_tool_calls", "reasoning", "include", "stream", "store", "text":
		default:
			delete(fields, key)
		}
	}
	// Add only the relay-generated key, never a caller or translator value.
	if cacheKey != "" {
		fields["prompt_cache_key"], _ = json.Marshal(cacheKey)
	}
	// Like the cache key, the tier comes from the relay, not client input.
	if serviceTier != "" {
		fields["service_tier"], _ = json.Marshal(serviceTier)
	}
	return json.Marshal(fields)
}

// cacheMember accepts one exact name. Case variants or a duplicate make the
// identity ambiguous without invalidating the rest of the request.
type cacheMember struct {
	seen  bool
	value json.RawMessage
}

func (m *cacheMember) add(want, key string, value json.RawMessage) {
	if !strings.EqualFold(key, want) {
		return
	}
	if m.seen || key != want {
		m.value = nil
	} else {
		m.value = value
	}
	m.seen = true
}

func cacheString(raw []byte, key string) string {
	// Track just the identity member. The decoder validates Unicode even
	// inside escaped strings and skips unrelated values without retaining them.
	dec := jsontext.NewDecoder(bytes.NewReader(raw), jsontext.AllowDuplicateNames(true))
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '{' {
		return ""
	}
	seen, value := false, ""
	for dec.PeekKind() == '"' {
		tok, err := dec.ReadToken()
		if err != nil {
			return ""
		}
		name := tok.String()
		if !strings.EqualFold(name, key) {
			if dec.SkipValue() != nil {
				return ""
			}
			continue
		}
		if seen || name != key {
			return ""
		}
		seen = true
		text, err := dec.ReadToken()
		if err != nil || text.Kind() != '"' {
			return ""
		}
		value = text.String()
	}
	if tok, err := dec.ReadToken(); err != nil || tok.Kind() != '}' {
		return ""
	}
	if _, err := dec.ReadToken(); !errors.Is(err, io.EOF) {
		return ""
	}
	return value
}

func (s *Server) codexCacheKey(metadata json.RawMessage, grant *chatgpt.CodexGrant) string {
	if grant == nil {
		return ""
	}
	// An opaque user_id can identify a person, not a conversation.
	userID := cacheString(metadata, "user_id")
	sessionID := cacheString([]byte(userID), "session_id")
	if strings.TrimSpace(sessionID) == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(s.cacheSalt))
	_, _ = io.WriteString(mac, grant.HistoryScope+":"+sessionID)
	return hex.EncodeToString(mac.Sum(nil))
}

func setCodexHeaders(req *http.Request, codex *chatgpt.CodexGrant, key string) {
	if codex == nil {
		return
	}
	req.Header.Set("Chatgpt-Account-Id", codex.AccountID)
	if key != "" {
		req.Header.Set("Session-Id", key)
	}
	req.Header.Set("Originator", "claude-proxy")
	req.Header.Set("Openai-Beta", "responses=experimental")
	req.Header.Set("User-Agent", "claude-proxy")
}

func (s *Server) servePlan(w *responseSummary, r *http.Request, id string, route model, body []byte, metadata json.RawMessage) {
	var args struct {
		Stream   bool       `json:"stream"`
		Messages []struct{} `json:"messages"`
	}
	if json.Unmarshal(body, &args) != nil || len(args.Messages) == 0 {
		localError(w, http.StatusBadRequest)
		return
	}
	var (
		access chatgpt.Grant
		codex  *chatgpt.CodexGrant
		target = planEndpoint
		err    error
	)
	switch route.upstream.mode {
	case planMode:
		access, err = chatgpt.Access(r.Context(), route.upstream.accountDir)
	case codexMode:
		var grant chatgpt.CodexGrant
		grant, err = route.upstream.codex.Access(r.Context())
		codex = &grant
		access = chatgpt.Grant{Token: grant.Token, HistoryScope: grant.HistoryScope}
		target = codexEndpoint
	}
	if err != nil {
		status := upstreamFailureStatus(r.Context(), err)
		if r.Context().Err() == nil {
			w.failureOrigin, w.failureCause = "credential", "unavailable"
			if errors.Is(err, chatgpt.ErrLogin) || errors.Is(err, chatgpt.ErrCodexCredentials) {
				w.failureCause = "invalid"
			}
		}
		switch {
		case errors.Is(err, chatgpt.ErrCodexCredentials):
			w.category, _ = errorDetails(status)
			planErrorText(w, status, "Codex credential expired or invalid: run pi or codex once to refresh.")
		case status == http.StatusServiceUnavailable:
			w.category = apiError
			planError(w, status)
		default:
			localError(w, status)
		}
		return
	}
	prefix := planScopedPrefix + access.HistoryScope + ":"
	if w.review != nil && w.review.refreshPlanHistory(body, prefix) != nil {
		localError(w, http.StatusBadRequest)
		return
	}
	body = rewritePlanHistory(body, prefix)
	cacheKey := s.codexCacheKey(metadata, codex)
	converted, err := planRequest(r.Context(), route.upstreamModel, body, cacheKey, route.serviceTier)
	if err != nil {
		localError(w, http.StatusBadRequest)
		return
	}
	s.probeCache(w, r, converted, cacheKey, codex != nil)
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, target, io.NopCloser(bytes.NewReader(converted)))
	if err != nil {
		localError(w, http.StatusBadGateway)
		return
	}
	req.ContentLength = int64(len(converted))
	req.Header.Set("Content-Type", mediaJSON)
	req.Header.Set("Accept", mediaSSE)
	req.Header.Set("Authorization", "Bearer "+access.Token)
	setCodexHeaders(req, codex, cacheKey)
	if id != route.upstreamModel {
		w.planAlias = id
	}
	w.forwarded = true
	w.usage = &usageTap{}
	resp, err := idleTransport{s}.RoundTrip(req)
	if err != nil {
		if r.Context().Err() == nil {
			w.failureOrigin, w.failureCause = failureTransport, transportCause(err)
		}
		localError(w, upstreamFailureStatus(r.Context(), err))
		return
	}
	defer func() { _ = resp.Body.Close() }()
	s.quotas.observe(route.label, access.HistoryScope, resp.Header)
	if id := upstreamRequestID(resp.Header); id != "" {
		w.Header().Set("Request-Id", id)
	}
	w.Header().Set("Cache-Control", "no-store")
	if resp.StatusCode != http.StatusOK {
		writePlanHTTPFailure(w, resp, codex != nil)
		return
	}
	contentType := resp.Header.Get("Content-Type")
	if route.upstream.mode != codexMode || contentType != "" {
		media, _, mediaErr := mime.ParseMediaType(contentType)
		if mediaErr != nil || media != mediaSSE {
			w.failureOrigin, w.failureCause = failureProvider, "invalid_content_type"
			planError(w, http.StatusBadGateway)
			return
		}
	}
	// The ChatGPT Codex backend streams SSE without a Content-Type header.
	if err = writePlanEvents(r.Context(), w, resp.Body, id, body, converted, args.Stream, prefix); err != nil {
		if r.Context().Err() == nil && !errors.Is(err, errIdleTimeout) {
			w.failureOrigin, w.failureCause = failureProvider, "invalid_stream"
		}
		if w.status == 0 {
			if r.Context().Err() != nil {
				w.category = apiError
			}
			planError(w, upstreamFailureStatus(r.Context(), err))
			return
		}
		panic(http.ErrAbortHandler)
	}
}

func upstreamFailureStatus(ctx context.Context, err error) int {
	var networkErr net.Error
	switch {
	case ctx.Err() != nil:
		return statusClientClosed
	case errors.As(err, &networkErr) && networkErr.Timeout():
		return http.StatusGatewayTimeout
	case errors.Is(err, chatgpt.ErrUnavailable), errors.Is(err, chatgpt.ErrCodexUnavailable):
		return http.StatusServiceUnavailable
	case errors.Is(err, chatgpt.ErrLogin), errors.Is(err, chatgpt.ErrCodexCredentials):
		return http.StatusUnauthorized
	default:
		return http.StatusBadGateway
	}
}

func planErrorBody(status int) []byte {
	return planErrorBodyText(status, "")
}

func planErrorBodyText(status int, message string) []byte {
	kind, _ := errorDetails(status)
	if status >= 500 && status != http.StatusGatewayTimeout {
		kind = apiError
	}
	if message == "" {
		message = planFailedMessage
		if status == http.StatusServiceUnavailable {
			message = "ChatGPT plan service is temporarily unavailable."
		}
	}
	out, _ := json.Marshal(map[string]any{"type": eventError, eventError: map[string]string{"type": kind, responseMessage: message}})
	return out
}

func planError(w *responseSummary, status int) {
	planErrorText(w, status, "")
}

func planErrorText(w *responseSummary, status int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", mediaJSON)
	w.WriteHeader(status)
	_, _ = w.Write(planErrorBodyText(status, message))
}

type planToolCall struct {
	Type      string `json:"type"`
	Status    string `json:"status"`
	Name      string `json:"name"`
	CallID    string `json:"call_id"`
	Arguments string `json:"arguments"`
}

func (call planToolCall) validate() error {
	if call.Type != "function_call" {
		return nil
	}
	args := strings.TrimSpace(call.Arguments)
	if call.CallID == "" || call.Name == "" || (call.Status != "" && call.Status != "completed") || !strings.HasPrefix(args, "{") || !json.Valid([]byte(args)) {
		return errors.New("incomplete function call in Responses output")
	}
	return nil
}

type planEvent struct {
	Type     string       `json:"type"`
	Item     planToolCall `json:"item"`
	Response *struct {
		ID         string          `json:"id"`
		Status     string          `json:"status"`
		Output     json.RawMessage `json:"output"`
		Incomplete struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
	} `json:"response"`
}

// The SDK substitutes an empty input object for invalid completed tool arguments.
// Check the original response before handing its calls back to Claude Code.
func (e planEvent) validateTerminal(created string) error {
	r := e.Response
	if r == nil || r.ID == "" || (created != "" && created != r.ID) || (r.Status != "" && "response."+r.Status != e.Type) {
		return errors.New("invalid Responses terminal event")
	}
	if e.Type == planIncomplete && r.Incomplete.Reason != "max_output_tokens" && r.Incomplete.Reason != "content_filter" {
		return errors.New("unknown incomplete result")
	}
	dec := json.NewDecoder(bytes.NewReader(r.Output))
	if token, err := dec.Token(); err != nil || token != json.Delim('[') {
		return errors.New("missing terminal response output")
	}
	for dec.More() {
		var item planToolCall
		if err := dec.Decode(&item); err != nil {
			return err
		}
		if item.Type == "function_call" && e.Type == planIncomplete {
			return errors.New("incomplete response contains tool calls")
		}
		if err := item.validate(); err != nil {
			return err
		}
	}
	return nil
}

func readPlanEvent(scanner *bufio.Scanner, data *bytes.Buffer) ([]byte, error) {
	data.Reset()
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 && data.Len() > 0 {
			return bytes.TrimSpace(data.Bytes()), nil
		}
		part, ok := bytes.CutPrefix(line, []byte("data:"))
		if !ok {
			continue
		}
		part = bytes.TrimPrefix(part, []byte(" "))
		if data.Len()+len(part)+1 > maxBodyBytes {
			return nil, errors.New("oversize Responses event")
		}
		data.Write(part)
		data.WriteByte('\n')
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return nil, io.ErrUnexpectedEOF
}

func writePlanEvents(ctx context.Context, w *responseSummary, src io.Reader, model string, original, converted []byte, stream bool, prefix string) error {
	scanner := bufio.NewScanner(io.LimitReader(src, maxPlanStreamBytes))
	scanner.Buffer(make([]byte, 4096), maxBodyBytes)
	var state any
	var review *reviewedStream
	if stream && w.review != nil {
		review = w.review.stream()
	}
	history := planStreamHistory{prefix: prefix, alias: w.planAlias}
	var data bytes.Buffer
	var created string
	// OpenAI can reject a request after response.created. Hold the first chunks
	// until the model produces output, so that a rejection keeps its HTTP status.
	var held []byte
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		event, err := readPlanEvent(scanner, &data)
		if err != nil {
			return err
		}
		var h planEvent
		if err = json.Unmarshal(event, &h); err != nil || h.Type == "" {
			return errors.New("invalid Responses event")
		}
		if h.Type == "response.failed" || h.Type == eventError {
			return writePlanFailure(w, event)
		}
		if h.Type == planCreated {
			if created != "" || h.Response == nil || h.Response.ID == "" {
				return errors.New("invalid Responses start")
			}
			created = h.Response.ID
		}
		done := h.Type == planCompleted || h.Type == planIncomplete
		if done {
			if err = h.validateTerminal(created); err != nil {
				return err
			}
		}
		if h.Type == "response.output_item.done" {
			if err = h.Item.validate(); err != nil {
				return err
			}
		}
		if stream {
			if created == "" {
				return errors.New("missing response.created")
			}
			chunks := builtin.Registry().TranslateStream(ctx, translator.FormatCodex, translator.FormatClaude, model, original, converted, append([]byte("data: "), event...), &state)
			held, err = planStreamChunks(ctx, w, &history, review, held, chunks, h.Type == planIncomplete)
			if err != nil {
				return err
			}
			if len(held) > 0 && !planPreamble(h.Type) {
				if w.status == 0 {
					w.Header().Set("Content-Type", mediaSSE)
				}
				if _, err = w.Write(held); err != nil {
					return err
				}
				if err = w.FlushError(); err != nil {
					return err
				}
				held = held[:0]
			}
		} else if done {
			out := builtin.Registry().TranslateNonStream(ctx, translator.FormatCodex, translator.FormatClaude, model, original, converted, event, &state)
			return writePlanMessage(ctx, w, &history, out, prefix, h.Type == planIncomplete)
		}
		if done {
			return review.complete()
		}
	}
}

func planStreamChunks(ctx context.Context, w *responseSummary, history *planStreamHistory, review *reviewedStream, held []byte, chunks [][]byte, incomplete bool) ([]byte, error) {
	if review != nil {
		review.incomplete = incomplete
	}
	for _, chunk := range chunks {
		chunk = history.mark(chunk, w)
		if review != nil {
			next, err := review.chunk(ctx, chunk)
			if err != nil {
				return nil, err
			}
			chunk = next
		}
		held = append(held, chunk...)
	}
	return held, nil
}

func writePlanMessage(ctx context.Context, w *responseSummary, history *planStreamHistory, out []byte, prefix string, incomplete bool) error {
	if len(out) == 0 {
		return errors.New("empty translated response")
	}
	out = history.message(markPlanJSON(out, prefix), w)
	if w.review != nil {
		next, err := w.review.message(ctx, out, incomplete)
		if err != nil {
			return err
		}
		out = next
	}
	w.Header().Set("Content-Type", mediaJSON)
	_, err := w.Write(out)
	return err
}

// planPreamble reports whether an event comes before any model output.
func planPreamble(kind string) bool {
	switch kind {
	case planCreated, planQueued, planInProgress, planMetadata:
		return true
	}
	return false
}

type planFailure struct {
	code    string // bounded label, safe to log
	status  int
	message string
	known   bool // the code decides the status and message
}

// parsePlanFailure reads the error code of a failure event or HTTP error body.
// Provider messages can contain request details, so they are never returned.
func parsePlanFailure(raw []byte) planFailure {
	type detail struct {
		Code string `json:"code"`
		Type string `json:"type"`
	}
	var body struct {
		Code     string `json:"code"`
		Error    detail `json:"error"`
		Response struct {
			Error detail `json:"error"`
		} `json:"response"`
	}
	failure := planFailure{status: http.StatusBadGateway}
	if json.Unmarshal(raw, &body) != nil {
		return failure
	}
	for _, code := range []string{body.Code, body.Error.Code, body.Response.Error.Code, body.Error.Type, body.Response.Error.Type} {
		label := tokenLabel(code)
		if failure.code == "" {
			failure.code = label
		}
		switch label {
		case "context_length_exceeded":
			failure.status, failure.message = http.StatusBadRequest, promptTooLongMessage
		case "rate_limit_exceeded", "subscription_sharing_usage_limit_exceeded", "usage_limit_reached", "insufficient_quota":
			failure.status = http.StatusTooManyRequests
		case "invalid_prompt", "invalid_request_error":
			failure.status = http.StatusBadRequest
		default:
			continue
		}
		failure.known = true
		return failure
	}
	return failure
}

func writePlanHTTPFailure(w *responseSummary, resp *http.Response, codex bool) {
	w.failureOrigin, w.failureCause = failureProvider, "http_status"
	status := resp.StatusCode
	if status < 400 || status > 599 {
		status = http.StatusBadGateway
	}
	if _, ok := retryAfter(resp.Header, time.Now()); ok {
		w.Header().Set("Retry-After", resp.Header.Get("Retry-After"))
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, maxPlanErrorBytes))
	failure := parsePlanFailure(body)
	w.failureCode = failure.code
	message := failure.message
	switch {
	case message != "":
		status = failure.status
	case status == http.StatusUnauthorized && codex:
		message = codexSignInMessage
	case status == http.StatusUnauthorized:
		message = planSignInMessage
	}
	planErrorText(w, status, message)
}

func writePlanFailure(w *responseSummary, event []byte) error {
	failure := parsePlanFailure(event)
	w.failureOrigin, w.failureCause, w.failureCode = failureProvider, "unknown_code", failure.code
	if failure.known {
		w.failureCause = failure.code
	}
	if w.status == 0 {
		planErrorText(w, failure.status, failure.message)
		return nil
	}
	// The HTTP response already started. Surface one terminal Anthropic error
	// event, retaining the upstream failure classification in the usage tap.
	if _, err := fmt.Fprintf(w, "event: error\ndata: %s\n\n", planErrorBodyText(failure.status, failure.message)); err != nil {
		return err
	}
	return w.FlushError()
}
