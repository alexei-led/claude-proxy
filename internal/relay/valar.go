package relay

import (
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
)

const (
	authValarSSO = "valar_sso"
	valarOrigin  = "https://api.valarhq.ai"
)

type valarSessionKey struct{}
type valarSession struct {
	Token    string `json:"api_key"`
	Endpoint string `json:"endpoint"`
	Ended    string `json:"sso_ended_at"`
	UserID   string `json:"user_id"`
}

// Valar owns login, expiration, logout and replacement of the session. Keep
// credentials out of the immutable configuration and read the private file
// once per logical request so concurrent agents can pick up a new login.
func valarConfigPath(config string, entry upstreamConfig) (string, error) {
	if entry.Auth.GatewayBaseURL == "" {
		if entry.MessagesURL != valarOrigin+messagesPath || (entry.CountTokensURL != "" && entry.CountTokensURL != valarOrigin+countTokensPath) {
			return "", errors.New("valar_sso requires the public Valar Messages endpoint")
		}
	} else if err := validValarGateway(entry); err != nil {
		return "", err
	}
	path := entry.Auth.KeyFile
	if path == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", errors.New("cannot locate the Valar CLI configuration")
		}
		path = filepath.Join(home, ".valar", "config.json")
	} else if !filepath.IsAbs(path) {
		path = filepath.Join(filepath.Dir(config), path)
	}
	return filepath.Abs(path)
}

// valarGatewayRoute holds the request headers a trusted gateway reads to select Valar. Only the relay sets them.
var valarGatewayRoute = map[string]string{"X-Dci-Gw-Upstream": "valar", "X-Valar-Completion-Window": "asap", "X-Dci-Gw-Version": "v2"}

// validValarGateway accepts only an explicit HTTPS base whose Messages URL is that base plus /v1/messages.
// The gateway's Valar route takes no token-count endpoint.
func validValarGateway(entry upstreamConfig) error {
	base := entry.Auth.GatewayBaseURL
	parsed, err := endpoint(base + messagesPath)
	if err != nil || parsed.Scheme != "https" || parsed.Hostname() == "" || strings.HasSuffix(base, "/") || parsed.EscapedPath() != parsed.Path || path.Clean(parsed.Path) != parsed.Path || entry.MessagesURL != base+messagesPath || entry.CountTokensURL != "" {
		return errors.New("invalid trusted Valar gateway configuration")
	}
	return nil
}

func readValarSession(path string) (valarSession, error) {
	var session valarSession
	raw, err := readPrivate(path, true, maxConfigBytes)
	if err != nil || json.Unmarshal(raw, &session) != nil || session.Ended != "" {
		return valarSession{}, errors.New("cannot read active Valar sign-in")
	}
	origin := strings.TrimSuffix(session.Endpoint, "/")
	if session.Endpoint != "" && origin != valarOrigin && origin != valarOrigin+"/v1" {
		return valarSession{}, errors.New("unexpected endpoint for Valar sign-in")
	}
	suffix, ok := strings.CutPrefix(session.Token, "vlrsso_")
	if !ok || suffix == "" || len(session.Token) > maxSecretBytes {
		return valarSession{}, errors.New("expected a Valar SSO sign-in")
	}
	for _, ch := range session.Token {
		if ch <= 0x20 || ch >= 0x7f || ch == ',' {
			return valarSession{}, errors.New("invalid Valar sign-in")
		}
	}
	return session, nil
}

func (v valarSession) authorize(h http.Header, direct bool) {
	h.Set("Authorization", "Bearer "+v.Token)
	h.Set("X-Valar-Harness", "claude")
	// The gateway can attribute the request by token. Send the optional CLI
	// label only to Valar itself and only in its normalized client-id format.
	if direct && v.UserID != "" && len(v.UserID) <= 64 && strings.Trim(v.UserID, "abcdefghijklmnopqrstuvwxyz0123456789._-@+") == "" {
		h.Set("X-Valar-Client-Id", v.UserID)
	}
}
