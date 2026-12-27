package chatgpt

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	codexClientID       = "app_EMoamEEZ73f0CkXaXp7hrann" // #nosec G101 -- public OAuth client identifier.
	codexRefreshSkew    = 5 * time.Minute
	codexRefreshRetry   = 15 * time.Second
	codexRepairLockWait = 250 * time.Millisecond
	codexRequestTimeout = 30 * time.Second
	credentialReadTries = 3
	credentialReadPoll  = 10 * time.Millisecond
	grantTypeField      = "grant_type"
	contentTypeHeader   = "Content-Type"
	jsonMediaType       = "application/json"
	refreshTokenField   = "refresh_token"
	refreshField        = "refresh"
	chatgptAuthMode     = "chatgpt"
)

// codexTokenEndpoint and codexRotationWait are variables so tests can substitute
// a local token service and shorten the wait for an owner's pending commit.
//
// #nosec G101 -- public OAuth token endpoint, not a credential.
var (
	codexTokenEndpoint = "https://auth.openai.com/oauth/token"
	codexRotationWait  = 2 * time.Second
	codexPersistRetry  = 15 * time.Second
)

// ErrCodexCredentials means the reused Codex CLI or Pi credential needs sign-in.
var ErrCodexCredentials = errors.New("codex credential unavailable: run pi or codex to refresh")

// ErrCodexUnavailable means the credential service is temporarily unavailable.
var ErrCodexUnavailable = errors.New("codex credential service is unavailable")

// CodexGrant is one access token bound to the credential store and account.
type CodexGrant struct {
	Token        string
	AccountID    string
	HistoryScope string
}

type codexFormat int

const (
	codexCLIFormat codexFormat = iota
	piAuthFormat
)

type codexCredential struct {
	access  string
	refresh string
	account string
	expires time.Time
	format  codexFormat
}

func (c codexCredential) due(now time.Time) bool {
	return c.access == "" || c.expires.IsZero() || !now.Add(codexRefreshSkew).Before(c.expires)
}

type codexTokens struct {
	access  string
	refresh string
	id      string
	expires time.Time
}

// CodexSource reads one credential stored by Codex CLI or Pi. A refresh takes
// the same file lock as the owning tool and writes the rotated grant back.
type CodexSource struct {
	file       string
	credential string
	format     codexFormat
	tokenURL   string
	client     *http.Client
	mu         sync.Mutex
	retryAfter time.Time
	// spent is a refresh token whose exchange failed definitively; it must not
	// be replayed. fallback holds a rotated grant the store could not take.
	spent        string
	spentErr     error
	fallback     *codexCredential
	fallbackFor  string
	fallbackID   string
	persistAfter time.Time
	logger       *slog.Logger
	// reported holds the problems already logged for the refresh token
	// reportedFor, so requests that hit the same state add no records.
	reportedFor string
	reported    map[string]bool
}

// Audit events carry only the upstream name and a fixed category, never a
// token, account, path or file content.
const (
	eventRefreshStarted   = "credential refresh started"
	eventRefreshSucceeded = "credential refresh succeeded"
	eventRefreshFailed    = "credential refresh failed"
	eventOwnerRotated     = "credential rotated by owner"
	eventLockUnavailable  = "credential lock unavailable"
	eventNotWritable      = "credential store is not writable"
	eventPersistFailed    = "credential persist failed"
	eventRepaired         = "credential repaired"
	eventFallback         = "credential fallback in use"
	fallbackCurrentToken  = "current_token"
	fallbackMemoryGrant   = "memory_grant"
)

// SetLogger sends credential audit events to logger under the upstream name.
// A nil logger discards them.
func (s *CodexSource) SetLogger(upstream string, logger *slog.Logger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.logger = nil
	if logger != nil {
		s.logger = logger.With("upstream", upstream)
	}
}

func (s *CodexSource) event(level slog.Level, message, category string) {
	if s.logger == nil {
		return
	}
	var attrs []any
	if category != "" {
		attrs = []any{slog.String("category", category)}
	}
	if level == slog.LevelWarn {
		s.logger.Warn(message, attrs...)
		return
	}
	s.logger.Info(message, attrs...)
}

// warnOnce logs a problem once for each refresh token it affects.
func (s *CodexSource) warnOnce(refresh, message, category string) {
	if s.reported == nil || s.reportedFor != refresh {
		s.reportedFor, s.reported = refresh, map[string]bool{}
	}
	if key := message + "/" + category; !s.reported[key] {
		s.reported[key] = true
		s.event(slog.LevelWarn, message, category)
	}
}

// NewCodexSource validates the selected credential without contacting OpenAI.
// tokenURL and client are captured now so tests can replace the defaults.
func NewCodexSource(path, credential string) (*CodexSource, error) {
	if path == "" {
		return nil, errors.New("codex credential file is required")
	}
	parsed, err := readCodexCredential(path, credential)
	if err != nil {
		return nil, err
	}
	return &CodexSource{
		file: path, credential: credential, format: parsed.format,
		tokenURL: codexTokenEndpoint, client: client,
	}, nil
}

// Access returns a usable grant, renewing an expiring credential under the
// owning tool's lock. A renewed grant is persisted before this returns. If the
// write fails, the grant is served from memory and the write is retried later; a
// process exit before then loses the rotated refresh token.
func (s *CodexSource) Access(ctx context.Context) (CodexGrant, error) {
	credential, err := s.current()
	if err != nil {
		return CodexGrant{}, err
	}
	if !credential.due(time.Now()) {
		return s.grant(credential), nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	credential, err = s.current()
	if err != nil {
		return CodexGrant{}, err
	}
	if !credential.due(time.Now()) {
		return s.grant(credential), nil
	}
	credential, err = s.renew(ctx, credential)
	if err != nil {
		return CodexGrant{}, err
	}
	return s.grant(credential), nil
}

// HistoryScope identifies the account that the store holds now, without a
// refresh. It is empty when the store cannot be read.
func (s *CodexSource) HistoryScope() string {
	credential, err := s.current()
	if err != nil {
		return ""
	}
	return s.grant(credential).HistoryScope
}

func (s *CodexSource) current() (codexCredential, error) {
	credential, err := readCodexCredential(s.file, s.credential)
	if err != nil || credential.format != s.format {
		return codexCredential{}, ErrCodexCredentials
	}
	return credential, nil
}

// readCodexCredential retries a parse failure because Pi rewrites auth.json in
// place: a read during that write can see an empty or partial document.
func readCodexCredential(path, selection string) (codexCredential, error) {
	var last error
	for attempt := range credentialReadTries {
		body, err := readCredentialFile(path)
		if err == nil {
			var credential codexCredential
			credential, err = parseCodexCredential(body, selection)
			if err == nil {
				return credential, nil
			}
		}
		last = err
		if attempt+1 < credentialReadTries {
			time.Sleep(credentialReadPoll)
		}
	}
	return codexCredential{}, last
}

// renew runs with CodexSource.mu held.
func (s *CodexSource) renew(ctx context.Context, credential codexCredential) (codexCredential, error) {
	now := time.Now()
	if s.fallback != nil && s.fallbackFor != credential.refresh {
		s.clearFallback()
	}
	repairing := s.fallback != nil && s.fallbackFor == credential.refresh
	if repairing && now.Before(s.persistAfter) && now.Before(s.fallback.expires) {
		s.warnOnce(credential.refresh, eventFallback, fallbackMemoryGrant)
		return *s.fallback, nil
	}
	if !repairing {
		if cached, ok, cachedErr := s.cached(credential); ok {
			return cached, cachedErr
		}
		if now.Before(s.retryAfter) {
			if now.Before(credential.expires) {
				s.warnOnce(credential.refresh, eventFallback, fallbackCurrentToken)
				return credential, nil
			}
			return codexCredential{}, ErrCodexUnavailable
		}
	}
	lockWait := codexLockWait
	if repairing && time.Now().Before(s.fallback.expires) {
		lockWait = codexRepairLockWait
	}
	unlock, err := lockCredential(ctx, s.file, s.format, lockWait)
	if err != nil {
		return s.lockFailure(credential, repairing, err)
	}
	locked := true
	defer func() {
		if locked {
			unlock()
		}
	}()
	credential, err = s.current()
	if err != nil {
		return codexCredential{}, err
	}
	if !credential.due(time.Now()) {
		return credential, nil
	}
	repaired, served := s.repairLocked(credential)
	if served {
		return repaired, nil
	}
	credential = repaired
	if cached, ok, cachedErr := s.cached(credential); ok {
		return cached, cachedErr
	}
	// A caller that has already gone away must not start another exchange.
	if err = ctx.Err(); err != nil {
		return codexCredential{}, err
	}
	if err = requireWritable(s.file); err != nil {
		s.warnOnce(credential.refresh, eventNotWritable, "")
		// An unwritable store cannot be renewed; use the token until it expires.
		if time.Now().Before(credential.expires) {
			s.warnOnce(credential.refresh, eventFallback, fallbackCurrentToken)
			return credential, nil
		}
		return codexCredential{}, ErrCodexCredentials
	}
	spent := credential.refresh
	s.event(slog.LevelInfo, eventRefreshStarted, "")
	tokens, err := s.exchange(ctx, spent)
	if err != nil {
		category := "rejected"
		if errors.Is(err, ErrCodexUnavailable) {
			category = "unavailable"
		}
		s.event(slog.LevelWarn, eventRefreshFailed, category)
		if errors.Is(err, ErrCodexCredentials) {
			s.spent, s.spentErr = spent, err
			// The owning tool commits its own exchange under this same lock;
			// release it and wait briefly for that pending commit.
			locked = false
			unlock()
			if rotated, ok := s.awaitRotation(ctx, spent); ok {
				s.forgetSpent()
				s.event(slog.LevelInfo, eventOwnerRotated, "")
				return rotated, nil
			}
		}
		if errors.Is(err, ErrCodexUnavailable) {
			s.retryAfter = time.Now().Add(codexRefreshRetry)
		}
		if time.Now().Before(credential.expires) {
			s.warnOnce(spent, eventFallback, fallbackCurrentToken)
			return credential, nil
		}
		return codexCredential{}, err
	}
	return s.settle(credential, spent, tokens)
}

// settle adopts the token response, which is authoritative, and persists it.
func (s *CodexSource) settle(credential codexCredential, spent string, tokens codexTokens) (codexCredential, error) {
	account, _, err := tokenIdentity(tokens.access)
	if err != nil || account == "" {
		s.event(slog.LevelWarn, eventRefreshFailed, "invalid_token")
		return codexCredential{}, ErrCodexCredentials
	}
	s.event(slog.LevelInfo, eventRefreshSucceeded, "")
	s.reported = nil
	rotated := credential
	rotated.access = tokens.access
	rotated.refresh = tokens.refresh
	rotated.account = account
	rotated.expires = tokens.expires
	if err = s.persist(rotated, tokens.id); err != nil {
		// The store cannot take the rotated grant; keep it in memory and retry
		// the write while it can still repair the shared login.
		s.fallback, s.fallbackFor, s.fallbackID = &rotated, spent, tokens.id
		s.persistAfter = time.Now().Add(codexPersistRetry)
		s.spent, s.spentErr = spent, ErrCodexCredentials
		s.warnOnce(spent, eventPersistFailed, "")
		s.warnOnce(spent, eventFallback, fallbackMemoryGrant)
		return rotated, nil //nolint:nilerr // The rotated grant is served from memory while write-back is retried.
	}
	s.forgetSpent()
	return rotated, nil
}

// lockFailure keeps a still-valid token, or a rotated grant held in memory,
// usable when the owner's lock is unavailable or contended.
func (s *CodexSource) lockFailure(credential codexCredential, repairing bool, err error) (codexCredential, error) {
	now := time.Now()
	if errors.Is(err, ErrCodexUnavailable) {
		s.warnOnce(credential.refresh, eventLockUnavailable, "")
	}
	if repairing && now.Before(s.fallback.expires) {
		s.persistAfter = now.Add(codexPersistRetry)
	}
	if s.fallback != nil && s.fallbackFor == credential.refresh && time.Now().Before(s.fallback.expires) {
		s.warnOnce(credential.refresh, eventFallback, fallbackMemoryGrant)
		return *s.fallback, nil
	}
	if errors.Is(err, ErrCodexUnavailable) && time.Now().Before(credential.expires) {
		s.warnOnce(credential.refresh, eventFallback, fallbackCurrentToken)
		return credential, nil
	}
	return codexCredential{}, err
}

// cached reports the in-memory state of a token whose exchange is spent.
func (s *CodexSource) cached(credential codexCredential) (codexCredential, bool, error) {
	now := time.Now()
	if s.spent == "" {
		return codexCredential{}, false, nil
	}
	if s.spent != credential.refresh {
		s.forgetSpent()
		return codexCredential{}, false, nil
	}
	if now.Before(credential.expires) {
		s.warnOnce(credential.refresh, eventFallback, fallbackCurrentToken)
		return credential, true, nil
	}
	if s.spentErr == nil {
		return codexCredential{}, true, ErrCodexCredentials
	}
	return codexCredential{}, true, s.spentErr
}

func (s *CodexSource) forgetSpent() {
	s.spent, s.spentErr = "", nil
}

func (s *CodexSource) clearFallback() {
	s.fallback, s.fallbackFor, s.fallbackID = nil, "", ""
}

// repairLocked persists an in-memory rotated grant when the store allows it. It
// runs with the owner's lock held and the credential freshly re-read. A grant
// that is persisted but already due returns served=false so renewal continues
// with the newly saved refresh token.
func (s *CodexSource) repairLocked(credential codexCredential) (codexCredential, bool) {
	if s.fallback == nil {
		return credential, false
	}
	if s.fallbackFor != credential.refresh {
		s.clearFallback()
		return credential, false
	}
	now := time.Now()
	// A cooldown protects a still-servable fallback; once it expires, repair is
	// the only recovery and must not wait for the cooldown.
	if now.Before(s.fallback.expires) && now.Before(s.persistAfter) {
		return *s.fallback, true
	}
	if err := requireWritable(s.file); err != nil {
		s.warnOnce(credential.refresh, eventPersistFailed, "")
		s.persistAfter = now.Add(codexPersistRetry)
		if now.Before(s.fallback.expires) {
			return *s.fallback, true
		}
		return credential, false
	}
	if err := s.persist(*s.fallback, s.fallbackID); err != nil {
		s.warnOnce(credential.refresh, eventPersistFailed, "")
		s.persistAfter = now.Add(codexPersistRetry)
		if now.Before(s.fallback.expires) {
			return *s.fallback, true
		}
		return credential, false
	}
	settled := *s.fallback
	s.clearFallback()
	s.forgetSpent()
	s.reported = nil
	s.event(slog.LevelInfo, eventRepaired, "")
	if settled.due(now) {
		return settled, false
	}
	return settled, true
}

// awaitRotation waits for the owning tool to persist a replacement grant after
// our exchange of the same refresh token failed.
func (s *CodexSource) awaitRotation(ctx context.Context, spent string) (codexCredential, bool) {
	deadline := time.Now().Add(codexRotationWait)
	for {
		credential, err := s.current()
		if err == nil && credential.refresh != spent && time.Now().Before(credential.expires) {
			s.fallback, s.fallbackFor = nil, ""
			return credential, true
		}
		if !time.Now().Before(deadline) {
			return codexCredential{}, false
		}
		select {
		case <-ctx.Done():
			return codexCredential{}, false
		case <-time.After(codexLockPoll):
		}
	}
}

func (s *CodexSource) exchange(ctx context.Context, refresh string) (codexTokens, error) {
	if refresh == "" {
		return codexTokens{}, ErrCodexCredentials
	}
	form := url.Values{
		grantTypeField:    {"refresh_token"},
		clientIDField:     {codexClientID},
		refreshTokenField: {refresh},
	}
	// The grant is single-use: finish the exchange even when the client leaves.
	requestContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), codexRequestTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(requestContext, http.MethodPost, s.tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return codexTokens{}, ErrCodexCredentials
	}
	req.Header.Set(contentTypeHeader, "application/x-www-form-urlencoded")
	req.GetBody = nil
	// A failed dial or TLS handshake cannot have spent the rotating grant, but
	// a reply lost after connection establishment may have spent it.
	var connected atomic.Bool
	trace := &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }}
	resp, err := s.client.Do(req.WithContext(httptrace.WithClientTrace(requestContext, trace)))
	if err != nil {
		if !connected.Load() {
			return codexTokens{}, ErrCodexUnavailable
		}
		return codexTokens{}, ErrCodexCredentials
	}
	defer func() { _ = resp.Body.Close() }()
	// A 408 is sent when the server did not receive the complete request, so the
	// grant may not have been spent; keep it retryable.
	if resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return codexTokens{}, ErrCodexUnavailable
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxCredentialBytes+1))
	if resp.StatusCode != http.StatusOK || err != nil || len(body) > maxCredentialBytes {
		return codexTokens{}, ErrCodexCredentials
	}
	var response struct {
		Access    string `json:"access_token"`
		Refresh   string `json:"refresh_token"`
		ID        string `json:"id_token"`
		ExpiresIn int64  `json:"expires_in"`
	}
	if json.Unmarshal(body, &response) != nil || response.Access == "" || response.ExpiresIn <= 0 {
		return codexTokens{}, ErrCodexCredentials
	}
	// Codex keeps the previous refresh token when the response omits a rotation.
	if response.Refresh == "" {
		response.Refresh = refresh
	}
	return codexTokens{
		access: response.Access, refresh: response.Refresh, id: response.ID,
		expires: time.Now().Add(time.Duration(response.ExpiresIn) * time.Second),
	}, nil
}

func (s *CodexSource) persist(credential codexCredential, idToken string) error {
	body, err := readCredentialFile(s.file)
	if err != nil {
		return ErrCodexCredentials
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(body, &document); err != nil {
		return ErrCodexCredentials
	}
	if err := s.updateDocument(document, credential, idToken); err != nil {
		return err
	}
	encoded, err := json.MarshalIndent(document, "", "  ")
	if err != nil {
		return ErrCodexCredentials
	}
	if err := writeCredentialFile(s.file, encoded); err != nil {
		return ErrCodexCredentials
	}
	return nil
}

func (s *CodexSource) updateDocument(document map[string]json.RawMessage, credential codexCredential, idToken string) error {
	switch s.format {
	case codexCLIFormat:
		var tokens map[string]json.RawMessage
		raw, ok := document["tokens"]
		if !ok || json.Unmarshal(raw, &tokens) != nil || tokens == nil {
			return ErrCodexCredentials
		}
		tokens["access_token"] = encodeJSON(credential.access)
		tokens[refreshTokenField] = encodeJSON(credential.refresh)
		tokens["account_id"] = encodeJSON(credential.account)
		if idToken != "" {
			tokens["id_token"] = encodeJSON(idToken)
		}
		encoded, err := json.Marshal(tokens)
		if err != nil {
			return ErrCodexCredentials
		}
		document["tokens"] = encoded
		document["last_refresh"] = encodeJSON(time.Now().UTC().Format(time.RFC3339Nano))
	case piAuthFormat:
		var entry map[string]json.RawMessage
		raw, ok := document[s.credential]
		if !ok || json.Unmarshal(raw, &entry) != nil || entry == nil {
			return ErrCodexCredentials
		}
		entry["access"] = encodeJSON(credential.access)
		entry[refreshField] = encodeJSON(credential.refresh)
		entry["expires"] = encodeJSON(credential.expires.UnixMilli())
		entry["accountId"] = encodeJSON(credential.account)
		encoded, err := json.Marshal(entry)
		if err != nil {
			return ErrCodexCredentials
		}
		document[s.credential] = encoded
	default:
		return ErrCodexCredentials
	}
	return nil
}

func (s *CodexSource) grant(credential codexCredential) CodexGrant {
	digest := sha256.Sum256([]byte("codex\x00" + s.file + "\x00" + s.credential + "\x00" + credential.account))
	return CodexGrant{
		Token: credential.access, AccountID: credential.account,
		HistoryScope: hex.EncodeToString(digest[:16]),
	}
}

type codexLogin struct {
	AuthMode string  `json:"auth_mode"`
	APIKey   *string `json:"OPENAI_API_KEY"`
	Tokens   struct {
		Access     string `json:"access_token"`
		Refresh    string `json:"refresh_token"`
		AccountID  string `json:"account_id"`
		Provenance struct {
			ClientID string `json:"client_id"`
			Issuer   string `json:"issuer"`
		} `json:"oauth_provenance"`
	} `json:"tokens"`
}

func parseCodexCredential(body []byte, selection string) (codexCredential, error) {
	var cli codexLogin
	// Codex accepts a legacy token envelope without auth_mode.
	if json.Unmarshal(body, &cli) == nil && (cli.AuthMode != "" || cli.Tokens.Access != "") {
		return parseCodexLogin(cli, selection)
	}
	if selection == "" {
		return codexCredential{}, errors.New("a Pi credential key is required")
	}
	var store map[string]json.RawMessage
	if err := json.Unmarshal(body, &store); err != nil {
		return codexCredential{}, errors.New("unsupported credential file")
	}
	raw, ok := store[selection]
	if !ok {
		return codexCredential{}, errors.New("selected Pi credential is missing")
	}
	var entry struct {
		Type      string `json:"type"`
		Access    string `json:"access"`
		Refresh   string `json:"refresh"`
		Expires   int64  `json:"expires"`
		AccountID string `json:"accountId"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil || entry.Type != "oauth" || entry.Access == "" || entry.Refresh == "" || entry.Expires <= 0 || entry.AccountID == "" {
		return codexCredential{}, errors.New("selected Pi credential is incomplete")
	}
	if account, _, err := tokenIdentity(entry.Access); err == nil && account != "" && account != entry.AccountID {
		return codexCredential{}, errors.New("pi credential account mismatch")
	}
	return codexCredential{
		access: entry.Access, refresh: entry.Refresh, account: entry.AccountID,
		expires: time.UnixMilli(entry.Expires), format: piAuthFormat,
	}, nil
}

// parseCodexLogin validates a Codex CLI login. An API key takes precedence over
// tokens when no mode is recorded, and an explicit OAuth authority must be the
// public issuer this fixed-endpoint route exchanges with.
func parseCodexLogin(cli codexLogin, selection string) (codexCredential, error) {
	if cli.AuthMode != "" && cli.AuthMode != chatgptAuthMode {
		return codexCredential{}, errors.New("codex credential is not a ChatGPT plan login")
	}
	if cli.AuthMode == "" && cli.APIKey != nil && *cli.APIKey != "" {
		return codexCredential{}, errors.New("codex credential is not a ChatGPT plan login")
	}
	if selection != "" {
		return codexCredential{}, errors.New("a credential key applies only to a Pi auth file")
	}
	if cli.Tokens.Access == "" || cli.Tokens.Refresh == "" {
		return codexCredential{}, errors.New("codex credential is incomplete")
	}
	if cli.Tokens.Provenance.ClientID != "" && cli.Tokens.Provenance.ClientID != codexClientID {
		return codexCredential{}, errors.New("unsupported Codex OAuth client")
	}
	if recorded := strings.TrimSuffix(cli.Tokens.Provenance.Issuer, "/"); recorded != "" && recorded != issuer {
		return codexCredential{}, errors.New("unsupported Codex OAuth issuer")
	}
	account, expires, err := tokenIdentity(cli.Tokens.Access)
	if err != nil || expires.IsZero() {
		return codexCredential{}, errors.New("codex access token has no expiry")
	}
	if cli.Tokens.AccountID != "" && account != "" && cli.Tokens.AccountID != account {
		return codexCredential{}, errors.New("codex credential account mismatch")
	}
	if account == "" {
		account = cli.Tokens.AccountID
	}
	if account == "" {
		return codexCredential{}, errors.New("codex credential is incomplete")
	}
	return codexCredential{
		access: cli.Tokens.Access, refresh: cli.Tokens.Refresh,
		account: account, expires: expires, format: codexCLIFormat,
	}, nil
}

func tokenIdentity(access string) (string, time.Time, error) {
	parts := strings.Split(access, ".")
	if len(parts) != 3 {
		return "", time.Time{}, errors.New("access token is not a JWT")
	}
	payload, err := decodeJWTPart(parts[1])
	if err != nil {
		return "", time.Time{}, errors.New("invalid access token")
	}
	var claims struct {
		Expires int64 `json:"exp"`
		Auth    struct {
			Account string `json:"chatgpt_account_id"`
		} `json:"https://api.openai.com/auth"`
	}
	if err := json.Unmarshal(payload, &claims); err != nil {
		return "", time.Time{}, errors.New("invalid access token claims")
	}
	var expires time.Time
	if claims.Expires > 0 {
		expires = time.Unix(claims.Expires, 0)
	}
	return claims.Auth.Account, expires, nil
}

func decodeJWTPart(part string) ([]byte, error) {
	if decoded, err := base64.RawURLEncoding.DecodeString(part); err == nil {
		return decoded, nil
	}
	return base64.URLEncoding.DecodeString(part)
}

func encodeJSON(value any) json.RawMessage {
	encoded, err := json.Marshal(value)
	if err != nil {
		return json.RawMessage("null")
	}
	return encoded
}

func readCredentialFile(path string) ([]byte, error) {
	// #nosec G304 -- the operator selects this path; the opened inode is validated below.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, errors.New("credential file is unavailable or unsafe")
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil {
		return nil, errors.New("credential file is unavailable or unsafe")
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Getuid() || !info.Mode().IsRegular() {
		return nil, errors.New("credential file is unavailable or unsafe")
	}
	if mode := info.Mode().Perm(); mode != 0o400 && mode != 0o600 {
		return nil, errors.New("credential file has unsafe permissions")
	}
	body, err := io.ReadAll(io.LimitReader(file, maxCredentialBytes+1))
	if err != nil || len(body) > maxCredentialBytes {
		return nil, errors.New("credential file is unavailable or unsafe")
	}
	return bytes.TrimPrefix(body, []byte{0xef, 0xbb, 0xbf}), nil
}

func requireWritable(path string) error {
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm() != 0o600 {
		return errors.New("credential file is not writable")
	}
	// The write path creates and renames a temp file in this directory; prove it
	// can, so a single-use refresh token is never spent on an unpersistable grant.
	probe, err := os.CreateTemp(filepath.Dir(path), ".credential-probe-*")
	if err != nil {
		return errors.New("credential directory is not writable")
	}
	name := probe.Name()
	_ = probe.Close()
	if err = os.Remove(name); err != nil {
		return errors.New("credential directory is not writable")
	}
	return nil
}

func writeCredentialFile(path string, body []byte) error {
	directory := filepath.Dir(path)
	file, err := os.CreateTemp(directory, ".credential-*")
	if err != nil {
		return err
	}
	name := file.Name()
	remove := true
	defer func() {
		if remove {
			_ = os.Remove(name)
		}
	}()
	if err = file.Chmod(0o600); err != nil {
		_ = file.Close()
		return err
	}
	if _, err = file.Write(body); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Sync(); err != nil {
		_ = file.Close()
		return err
	}
	if err = file.Close(); err != nil {
		return err
	}
	if err = os.Rename(name, path); err != nil {
		return err
	}
	remove = false
	// #nosec G304 -- the parent directory of the validated credential file.
	if dir, openErr := os.Open(directory); openErr == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}
