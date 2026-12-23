package relay

import (
	"encoding/json"
	"net/http"
	"time"
)

// responseSummary records what the access log and stats need about one
// request, filters credential headers, and stamps the relay ID. The body is forwarded.
type responseSummary struct {
	review *safeguardReview
	http.ResponseWriter
	start             time.Time
	relayID           string
	failureOrigin     string
	failureCause      string
	failureCode       string // error code reported by the ChatGPT backend
	status            int
	bytes             int
	requestBytes      int
	category          string // set only for responses the relay generated itself
	model             string
	forwardedModel    string
	planAlias         string // nonempty when replacing the provider model in translated replies
	planReportedModel string
	upstream          string
	retries           int
	retryReasons      []string
	forwarded         bool          // the request was handed to the upstream proxy
	ttfb              time.Duration // until upstream response headers reached the client
	writeWait         time.Duration // limit for one blocked client write; zero is none
	requestID         string
	headerModel       string       // reported only by the final upstream x-valar-served-model header
	writeFailed       bool         // writing to the client failed: the client left
	expected          bool         // a rejection a healthy client causes; logged at TRACE
	usage             *usageTap    // only for forwarded Messages requests
	cacheProbe        *cacheProbe  // only with cache diagnostics on a Codex route
	returnMark        *pendingMark // main-chain Messages requests with a session ID
}

func (w *responseSummary) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *responseSummary) WriteHeader(status int) {
	// ReverseProxy forwards 1xx headers before ModifyResponse is called.
	stripCredentials(w.Header())
	if w.relayID != "" {
		w.Header().Set("X-Relay-Request-Id", w.relayID)
	}
	if status >= 200 && w.status == 0 {
		w.status = status
		if w.forwarded && w.category == "" && status >= 400 && w.failureOrigin == "" {
			w.failureOrigin, w.failureCause = failureProvider, "http_status"
		}
		if w.forwarded && w.category == "" {
			w.ttfb = time.Since(w.start)
			w.requestID = upstreamRequestID(w.Header())
			w.headerModel = headerReportedModel(w.Header())
			if w.usage != nil {
				w.usage.begin(w.Header())
			}
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *responseSummary) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	lift := w.boundWrite()
	n, err := w.ResponseWriter.Write(body)
	lift()
	w.bytes += n
	if err != nil {
		w.writeFailed = true
	}
	if w.usage != nil && w.category == "" {
		w.usage.write(body[:n])
	}
	return n, err
}

func (w *responseSummary) FlushError() error {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	lift := w.boundWrite()
	err := http.NewResponseController(w.ResponseWriter).Flush()
	lift()
	if err != nil {
		w.writeFailed = true
	}
	return err
}

// boundWrite limits the next client write, so a client that stops reading
// releases its slot. The returned func lifts the limit: a quiet stream stays open.
func (w *responseSummary) boundWrite() func() {
	if w.writeWait == 0 {
		return func() {}
	}
	controller := http.NewResponseController(w.ResponseWriter)
	// A test recorder has no connection to bound.
	_ = controller.SetWriteDeadline(time.Now().Add(w.writeWait))
	return func() { _ = controller.SetWriteDeadline(time.Time{}) }
}

func localError(w http.ResponseWriter, status int) {
	kind, message := errorDetails(status)
	if summary, ok := w.(*responseSummary); ok {
		summary.category = kind
	}
	w.Header().Set("Content-Type", mediaJSON)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(struct {
		Type  string `json:"type"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}{Type: eventError, Error: struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	}{Type: kind, Message: message}})
}

func errorDetails(status int) (string, string) {
	switch status {
	case http.StatusUnauthorized:
		return "authentication_error", "Authentication required."
	case http.StatusForbidden:
		return "permission_error", "Local request rejected."
	case http.StatusNotFound:
		return "not_found_error", "Route not found."
	case http.StatusMethodNotAllowed:
		return invalidRequestError, "Method not allowed."
	case http.StatusRequestEntityTooLarge:
		return "request_too_large", "Request body too large."
	case http.StatusUnsupportedMediaType:
		return invalidRequestError, "Unsupported request content type or encoding."
	case http.StatusTooManyRequests:
		return "rate_limit_error", "Relay is at capacity."
	case http.StatusServiceUnavailable:
		return apiError, "Relay is shutting down."
	case statusClientClosed:
		return apiError, "Client closed the request."
	case http.StatusBadGateway:
		return apiError, "Upstream connection failed."
	case http.StatusGatewayTimeout:
		return "timeout_error", "Upstream response timed out."
	default:
		return invalidRequestError, "Invalid request."
	}
}
