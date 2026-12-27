package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	maxBodyBytes      = 32 << 20
	maxInflight       = 8
	maxHeaderBytes    = 64 << 10
	readHeaderTimeout = 5 * time.Second
	readBodyTimeout   = 30 * time.Second
)

// statusClientClosed is nginx's code for a client that hung up; net/http has none.
const statusClientClosed = 499

// Server owns one profile's immutable routes and bounded transport.
type Server struct {
	classifierTransport *http.Transport
	quotaTransport      *http.Transport // nil without a polled quota
	config              *Config
	logger              *slog.Logger
	transport           *http.Transport
	proxies             map[*url.URL]*httputil.ReverseProxy
	slots               chan struct{}
	lifecycle           sync.Mutex
	draining            bool
	lastRequestDone     time.Time
	registeredClients   int
	trackingUncertain   bool
	catalog             []byte
	stats               *stats
	quotas              *quotas
	cacheSalt           string
	cacheDiag           *cacheDiagnostics // nil unless runtime.cache_diagnostics is set
	marks               *returnMarks
	// streamIdle is streamIdleTimeout; tests shorten it.
	streamIdle time.Duration
	// statsEvery is how often a traffic summary is logged; tests shorten it.
	statsEvery time.Duration
}

// NewServer creates a relay without binding or making outbound calls.
func NewServer(config *Config, logger *slog.Logger) *Server {
	server := &Server{
		config: config, logger: logger, transport: newTransport(config.MaxInflight(), config.ResponseHeaderWait()),
		proxies: make(map[*url.URL]*httputil.ReverseProxy), slots: make(chan struct{}, config.MaxInflight()),
		catalog: catalog(config), stats: newStats(time.Now()), statsEvery: statsInterval, cacheSalt: rand.Text(),
		marks: newReturnMarks(), streamIdle: streamIdleTimeout, quotas: newQuotas(config),
	}
	if config.classifier != nil {
		// A classified stream can hold a generation connection while it waits
		// for a verdict, even when both endpoints use the same host.
		server.classifierTransport = newTransport(config.MaxInflight(), classifierTimeout)
	}
	for _, meter := range server.quotas.meters {
		if meter.provider == quotaSynthetic && server.quotaTransport == nil {
			// A poll must not take a connection from a generation, or wait for one.
			server.quotaTransport = newTransport(1, quotaPollTimeout)
		}
	}
	if config.cacheDiag {
		server.cacheDiag = newCacheDiagnostics()
	}
	for _, entry := range config.models {
		route := entry.upstream
		if route.codex != nil {
			route.codex.SetLogger(entry.label, logger)
		}
		if route.mode == planMode || route.mode == codexMode {
			continue
		}
		for _, target := range []*url.URL{route.messages, route.count} {
			if target != nil {
				server.proxies[target] = server.proxy(route, target)
			}
		}
	}
	return server
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	summary := &responseSummary{ResponseWriter: w, start: time.Now(), relayID: rand.Text(), writeWait: s.streamIdle}
	kind := pathKind(r)
	defer s.finishRequest(r.Context(), summary, r.Method, kind)
	if !localAccess(r.Header, s.config.token) {
		// Claude Code probes connectivity without the local key.
		summary.expected = r.Method == http.MethodHead && kind == kindUnknown && len(r.Header.Values(localKeyHeader)) == 0
		localError(summary, http.StatusUnauthorized)
		return
	}
	if !localBoundary(r, s.config.listen) {
		localError(summary, http.StatusForbidden)
		return
	}
	if !validCredentials(r) {
		localError(summary, http.StatusBadRequest)
		return
	}
	if kind == kindUnknown {
		localError(summary, http.StatusNotFound)
		return
	}
	method := http.MethodPost
	if kind == kindModels || kind == kindQuota {
		method = http.MethodGet
	}
	if r.Method != method {
		summary.Header().Set("Allow", method)
		localError(summary, http.StatusMethodNotAllowed)
		return
	}
	if kind == kindModels {
		summary.Header().Set("Content-Type", mediaJSON)
		summary.Header().Set("Cache-Control", "no-store")
		_, _ = summary.Write(s.catalog)
		return
	}
	if kind == kindQuota {
		s.serveQuota(summary, r)
		return
	}
	s.lifecycle.Lock()
	if s.draining {
		s.lifecycle.Unlock()
		localError(summary, http.StatusServiceUnavailable)
		return
	}
	select {
	case s.slots <- struct{}{}:
		s.lifecycle.Unlock()
		defer func() {
			s.lifecycle.Lock()
			<-s.slots
			if s.config.managedFixed {
				s.lastRequestDone = time.Now()
			}
			s.lifecycle.Unlock()
		}()
	default:
		s.lifecycle.Unlock()
		localError(summary, http.StatusTooManyRequests)
		return
	}
	s.forward(summary, r.WithContext(context.WithValue(r.Context(), summaryKey{}, summary)), kind)
}

// finishRequest records stats and the access log for one request. It must be
// deferred directly: ReverseProxy aborts a response that breaks after its
// headers were sent with http.ErrAbortHandler, which is recovered here,
// recorded, and re-raised for net/http to handle.
func (s *Server) finishRequest(ctx context.Context, summary *responseSummary, method, kind string) {
	recovered := recover()
	err, _ := recovered.(error)
	if summary.usage != nil {
		summary.usage.finish()
		if summary.usage.errorType != "" && summary.failureOrigin == "" {
			summary.failureOrigin, summary.failureCause = failureProvider, "error_body"
			if summary.usage.mode == tapSSE {
				summary.failureCause = "error_event"
			}
		}
	}
	result := requestOutcome(summary, errors.Is(err, http.ErrAbortHandler), ctx.Err() != nil)
	if recovered != nil && !errors.Is(err, http.ErrAbortHandler) {
		result = outcomeInternalError
	}
	elapsed := time.Since(summary.start)
	if pending := summary.returnMark; pending != nil {
		switch {
		case result == outcomeOK:
			s.marks.commit(pending)
		case pending.added && summary.status == http.StatusBadRequest:
			s.marks.forget(pending)
		}
	}
	s.stats.record(kind, summary, result, elapsed)
	s.logRequest(ctx, summary, method, kind, result, elapsed)
	s.logCacheDiagnostics(ctx, summary, result)
	if recovered != nil {
		panic(recovered)
	}
}

func (s *Server) forward(w *responseSummary, r *http.Request, kind string) {
	if !jsonRequest(r) {
		localError(w, http.StatusUnsupportedMediaType)
		return
	}
	if r.ContentLength > maxBodyBytes {
		localError(w, http.StatusRequestEntityTooLarge)
		return
	}
	controller := http.NewResponseController(w)
	_ = controller.SetReadDeadline(time.Now().Add(readBodyTimeout))
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	_ = controller.SetReadDeadline(time.Time{})
	w.requestBytes = len(body)
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			localError(w, http.StatusRequestEntityTooLarge)
		} else {
			localError(w, http.StatusBadRequest)
		}
		return
	}
	id, metadata, err := requestRouting(body)
	if err != nil {
		localError(w, http.StatusBadRequest)
		return
	}
	entry, ok := s.config.models[id]
	if !ok {
		localError(w, http.StatusNotFound)
		return
	}
	w.model = boundedLabel(id)
	w.forwardedModel = modelLabel(id)
	w.upstream = entry.label
	target := entry.upstream.messages
	if kind == kindCountTokens {
		target = entry.upstream.count
	}
	if target == nil {
		// Claude Code then estimates the token count itself.
		w.expected = kind == kindCountTokens
		localError(w, http.StatusNotFound)
		return
	}
	if entry.autoMode {
		body, err = s.prepareSafeguards(w, r, body, kind == kindMessages)
		if err != nil {
			localError(w, http.StatusBadRequest)
			return
		}
	}
	if kind == kindMessages {
		w.returnMark = s.marks.track(id, metadata, r.Header)
	}
	if entry.upstream.mode == planMode || entry.upstream.mode == codexMode {
		w.forwardedModel = modelLabel(entry.upstreamModel)
		s.servePlan(w, r, id, entry, body, metadata)
		return
	}
	if entry.upstream.mode == authValarSSO {
		session, err := readValarSession(entry.upstream.valarFile)
		if err != nil {
			localError(w, http.StatusUnauthorized)
			return
		}
		r = r.WithContext(context.WithValue(r.Context(), valarSessionKey{}, session))
	}
	if entry.upstream.mode == authOAuth {
		if _, valid := oauthAuthorization(r.Header); !valid {
			localError(w, http.StatusUnauthorized)
			return
		}
	} else {
		body = stripToolPatterns(body)
	}
	body = nativePlanHistory(body)
	body = s.marks.apply(body, w.returnMark)
	// A non-replayable body prevents Transport from retrying a generation even
	// when the client supplies an idempotency header. Only the relay's own
	// retrier, which re-sends after a 503/529 or failed dial, gets the bytes.
	r.Body = io.NopCloser(bytes.NewReader(body))
	r.ContentLength = int64(len(body))
	r.GetBody = nil
	if entry.upstream.attempts > 1 {
		state := &replay{body: body}
		r = r.WithContext(context.WithValue(r.Context(), replayKey{}, state))
		defer func() { w.retries, w.retryReasons = state.retries, state.reasons }()
	}
	w.forwarded = true
	if kind == kindMessages {
		w.usage = &usageTap{}
	}
	s.proxies[target].ServeHTTP(w, r)
}

func jsonRequest(r *http.Request) bool {
	if len(r.Header.Values("Content-Type")) != 1 || len(r.Header.Values("Content-Encoding")) > 1 {
		return false
	}
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	encoding := r.Header.Get("Content-Encoding")
	return err == nil && media == mediaJSON && (encoding == "" || strings.EqualFold(encoding, "identity"))
}

func pathKind(r *http.Request) string {
	if r.URL.EscapedPath() != r.URL.Path {
		return kindUnknown
	}
	switch r.URL.Path {
	case modelsPath:
		return kindModels
	case quotaPath:
		return kindQuota
	case messagesPath:
		return kindMessages
	case countTokensPath:
		return kindCountTokens
	default:
		return kindUnknown
	}
}

func methodKind(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete, http.MethodConnect, http.MethodPatch:
		return method
	default:
		return "other"
	}
}

func localBoundary(r *http.Request, listen string) bool {
	if r.Host != listen {
		return false
	}
	for key := range r.Header {
		if strings.EqualFold(key, "Origin") || strings.HasPrefix(strings.ToLower(key), "sec-fetch-") {
			return false
		}
	}
	return true
}

func validCredentials(r *http.Request) bool {
	for _, key := range []string{"Authorization", "X-Api-Key", "Proxy-Authorization"} {
		if len(r.Header.Values(key)) > 1 {
			return false
		}
	}
	if len(r.Header.Values("Upgrade")) > 0 || len(r.Header.Values("Cookie")) > 0 || len(r.Header.Values("Proxy-Authorization")) > 0 {
		return false
	}
	// Inspect only parameter names. Parsing the whole query as form data
	// would reject otherwise valid raw semicolon values and alter fidelity.
	// Treat both common separators as boundaries when looking for credentials.
	for pair := range strings.FieldsFuncSeq(r.URL.RawQuery, func(ch rune) bool { return ch == '&' || ch == ';' }) {
		name, _, _ := strings.Cut(pair, "=")
		key, err := url.QueryUnescape(name)
		if err != nil {
			return false
		}
		switch strings.ToLower(key) {
		case "authorization", "auth", "api_key", "api-key", "apikey", "x-api-key", "access_token", "token", "key", "x-claude-proxy-key":
			return false
		}
	}
	return true
}

func requestRouting(body []byte) (string, json.RawMessage, error) {
	if !utf8.Valid(body) {
		return "", nil, errors.New("request must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return "", nil, errors.New("expected request object")
	}
	id := ""
	seen := false
	var metadata cacheMember
	for decoder.More() {
		keyToken, keyErr := decoder.Token()
		if keyErr != nil {
			return "", nil, errors.New("invalid request key")
		}
		key, ok := keyToken.(string)
		if !ok {
			return "", nil, errors.New("invalid request key")
		}
		var value json.RawMessage
		if err = decoder.Decode(&value); err != nil {
			return "", nil, errors.New("invalid request JSON")
		}
		if !strings.EqualFold(key, "model") {
			metadata.add("metadata", key, value)
			continue
		}
		if key != "model" || seen {
			return "", nil, errors.New("ambiguous model")
		}
		seen = true
		if err = json.Unmarshal(value, &id); err != nil || id == "" {
			return "", nil, errors.New("model must be a nonempty string")
		}
	}
	if _, err = decoder.Token(); err != nil {
		return "", nil, errors.New("invalid request object")
	}
	if _, err = decoder.Token(); !errors.Is(err, io.EOF) || !seen {
		return "", nil, errors.New("expected exactly one model and object")
	}
	return id, metadata.value, nil
}
