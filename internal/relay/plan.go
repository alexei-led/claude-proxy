package relay

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/translator/builtin"

	"github.com/alexei-led/claude-proxy/internal/chatgpt"
)

// planRequest constrains the converter output to fields accepted for plan usage.
func planRequest(ctx context.Context, model string, original []byte) ([]byte, error) {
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
	return json.Marshal(fields)
}

func (s *Server) servePlan(w *responseSummary, r *http.Request, model string, route *upstream, body []byte) {
	var args struct {
		Stream   bool              `json:"stream"`
		Messages []json.RawMessage `json:"messages"`
	}
	if json.Unmarshal(body, &args) != nil || len(args.Messages) == 0 {
		localError(w, http.StatusBadRequest)
		return
	}
	converted, err := planRequest(r.Context(), model, body)
	if err != nil {
		localError(w, http.StatusBadRequest)
		return
	}
	access, err := chatgpt.Access(r.Context(), route.accountDir)
	if err != nil {
		localError(w, http.StatusUnauthorized)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, planEndpoint, io.NopCloser(bytes.NewReader(converted)))
	if err != nil {
		localError(w, http.StatusBadGateway)
		return
	}
	req.ContentLength = int64(len(converted))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Authorization", "Bearer "+access)
	w.forwarded = true
	w.usage = &usageTap{}
	resp, err := s.transport.RoundTrip(req)
	if err != nil {
		localError(w, http.StatusBadGateway)
		return
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		status := resp.StatusCode
		if status < 400 || status > 599 {
			status = http.StatusBadGateway
		}
		if retry := resp.Header.Get("Retry-After"); retry != "" {
			w.Header().Set("Retry-After", retry)
		}
		planError(w, status)
		return
	}
	if err = writePlanEvents(r.Context(), w, resp.Body, model, body, converted, args.Stream); err != nil {
		if w.status == 0 {
			planError(w, http.StatusBadGateway)
			return
		}
		panic(http.ErrAbortHandler)
	}
}

func planErrorBody(status int) []byte {
	kind := "api_error"
	if status == http.StatusTooManyRequests {
		kind = "rate_limit_error"
	}
	if status == http.StatusUnauthorized {
		kind = "authentication_error"
	}
	out, _ := json.Marshal(map[string]any{"type": eventError, eventError: map[string]string{"type": kind, "message": "ChatGPT plan request failed."}})
	return out
}
func planError(w *responseSummary, status int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(planErrorBody(status))
}

func writePlanEvents(ctx context.Context, w *responseSummary, src io.Reader, model string, original, converted []byte, stream bool) error {
	scanner := bufio.NewScanner(src)
	scanner.Buffer(make([]byte, 4096), maxBodyBytes)
	var state any
	var data bytes.Buffer
	for scanner.Scan() {
		line := scanner.Text()
		if strings.HasPrefix(line, "data:") {
			part := strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " ")
			if data.Len()+len(part)+1 > maxBodyBytes {
				return errors.New("oversize Responses event")
			}
			data.WriteString(part)
			data.WriteByte('\n')
			continue
		}
		if line != "" || data.Len() == 0 {
			continue
		}
		event := bytes.TrimSpace(data.Bytes())
		var header struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(event, &header) != nil {
			return errors.New("invalid Responses event")
		}
		if header.Type == "response.failed" || header.Type == eventError {
			return writePlanFailure(w, event)
		}
		done := header.Type == "response.completed" || header.Type == "response.incomplete"
		reg := builtin.Registry()
		if stream {
			chunks := reg.TranslateStream(ctx, translator.FormatCodex, translator.FormatClaude, model, original, converted, append([]byte("data: "), event...), &state)
			for _, chunk := range chunks {
				if len(chunk) == 0 {
					continue
				}
				w.Header().Set("Content-Type", "text/event-stream")
				if _, err := w.Write(chunk); err != nil {
					return err
				}
				if err := w.FlushError(); err != nil {
					return err
				}
			}
		} else if done {
			out := reg.TranslateNonStream(ctx, translator.FormatCodex, translator.FormatClaude, model, original, converted, event, &state)
			if len(out) == 0 {
				return errors.New("empty translated response")
			}
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write(out)
			return err
		}
		if done {
			return nil
		}
		data.Reset()
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	return io.ErrUnexpectedEOF
}

func writePlanFailure(w *responseSummary, event []byte) error {
	type detail struct {
		Code string `json:"code"`
	}
	var failure struct {
		Code     string `json:"code"`
		Error    detail `json:"error"`
		Response struct {
			Error detail `json:"error"`
		} `json:"response"`
	}
	if err := json.Unmarshal(event, &failure); err != nil {
		return err
	}
	status := http.StatusBadGateway
	for _, code := range []string{failure.Code, failure.Error.Code, failure.Response.Error.Code} {
		switch code {
		case "rate_limit_exceeded", "subscription_sharing_usage_limit_exceeded":
			status = http.StatusTooManyRequests
		case "invalid_prompt", "invalid_request_error":
			status = http.StatusBadRequest
		}
	}
	if w.status == 0 {
		planError(w, status)
		return nil
	}
	// The HTTP response already started. Surface one terminal Anthropic error
	// event, retaining the upstream failure classification in the usage tap.
	if _, err := fmt.Fprintf(w, "event: error\ndata: %s\n\n", planErrorBody(status)); err != nil {
		return err
	}
	return w.FlushError()
}
