// Package relay implements a local native Anthropic transport.
package relay

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/alexei-led/claude-proxy/internal/chatgpt"
)

const (
	maxConfigBytes = 1 << 20
	maxSecretBytes = 16 << 10
	// DefaultRouterProvider is the router profile name a configuration selects when it names none.
	DefaultRouterProvider = "model-proxy"
)

const planMode = "chatgpt_plan"
const codexMode = "codex_oauth"
const planEndpoint = "https://api.openai.com/v1/responses"
const codexEndpointDefault = "https://chatgpt.com/backend-api/codex/responses"

// codexEndpoint is a variable so tests can substitute a local upstream.
var codexEndpoint = codexEndpointDefault

type authConfig struct {
	AccountDir     string `json:"account_dir,omitempty"`
	Mode           string `json:"mode"`
	KeyFile        string `json:"key_file,omitempty"`
	CredentialFile string `json:"credential_file,omitempty"`
	Credential     string `json:"credential,omitempty"`
	CodexHome      string `json:"codex_home,omitempty"`
	GatewayBaseURL string `json:"gateway_base_url,omitempty"`
}
type retryConfig struct {
	MaxAttempts int `json:"max_attempts"`
}
type upstreamConfig struct {
	MessagesURL    string       `json:"messages_url"`
	CountTokensURL string       `json:"count_tokens_url,omitempty"`
	Auth           authConfig   `json:"auth"`
	Retry          *retryConfig `json:"retry,omitempty"`
}
type modelConfig struct {
	AutoMode      bool    `json:"auto_mode,omitempty"`
	UpstreamModel *string `json:"upstream_model,omitempty"`
	ServiceTier   *string `json:"service_tier,omitempty"`
	Upstream      string  `json:"upstream"`
	DisplayName   string  `json:"display_name,omitempty"`
}
type runtimeConfig struct {
	IdleTimeout           string `json:"idle_timeout,omitempty"`
	MaxInflight           *int   `json:"max_inflight,omitempty"`
	ResponseHeaderTimeout string `json:"response_header_timeout,omitempty"`
	LogLevel              string `json:"log_level,omitempty"`
	ManagedFixedEndpoint  bool   `json:"managed_fixed_endpoint,omitempty"`
	CacheDiagnostics      bool   `json:"cache_diagnostics,omitempty"`
}

type fileConfig struct {
	AutoModeClassifier *classifierConfig         `json:"auto_mode_classifier,omitempty"`
	Runtime            runtimeConfig             `json:"runtime,omitempty"`
	Version            int                       `json:"version"`
	Profile            string                    `json:"profile"`
	Listen             string                    `json:"listen"`
	AccessTokenFile    string                    `json:"access_token_file"`
	RouterProvider     string                    `json:"router_provider,omitempty"`
	Upstreams          map[string]upstreamConfig `json:"upstreams"`
	Models             map[string]modelConfig    `json:"models"`
}
type upstream struct {
	valarFile    string
	valarGateway bool
	accountDir   string
	codex        *chatgpt.CodexSource
	messages     *url.URL
	count        *url.URL
	mode         string
	key          string
	attempts     int // total tries per request; 0 or 1 means no retry
}
type model struct {
	autoMode      bool
	upstreamModel string
	serviceTier   string
	upstream      *upstream
	label         string
	displayName   string
}

// Config is a validated, immutable snapshot of one profile.
type Config struct {
	classifier     *classifierTarget
	profile        string
	listen         string
	token          string
	routerProvider string
	models         map[string]model
	idleTimeout    time.Duration
	concurrency    int
	headerWait     time.Duration
	logLevel       *slog.Level // nil: the caller's default for its log destination
	fingerprint    [32]byte
	managedFixed   bool
	cacheDiag      bool
}

// Profile returns the selected profile label.
func (c *Config) Profile() string { return c.profile }

// Listen returns the validated loopback listener address.
func (c *Config) Listen() string { return c.listen }

// RouterProvider returns the claude-model-router profile name this configuration selects.
// The router selects the corresponding file in the child's Claude Code profile directory.
func (c *Config) RouterProvider() string { return c.routerProvider }

// LoadConfig validates and snapshots one profile without network access.
// Errors deliberately omit paths, supplied values and secret contents.
func LoadConfig(path string) (*Config, error) {
	raw, err := readConfig(path)
	if err != nil {
		return nil, err
	}
	token, err := loadSecret(path, raw.AccessTokenFile)
	if err != nil {
		return nil, err
	}
	var classifier *classifierTarget
	if raw.AutoModeClassifier != nil {
		classifier, err = compileClassifier(path, raw.AutoModeClassifier)
		if err != nil {
			return nil, err
		}
	}
	compiled := make(map[string]*upstream, len(raw.Upstreams))
	for label, entry := range raw.Upstreams {
		if !safeLabel(label) {
			return nil, errors.New("invalid upstream label")
		}
		route, compileErr := compileUpstream(path, entry)
		if compileErr != nil {
			return nil, compileErr
		}
		compiled[label] = route
	}
	settings, err := runtimeSettings(raw.Runtime)
	if err != nil {
		return nil, err
	}
	config := &Config{
		classifier: classifier, profile: raw.Profile, listen: raw.Listen, token: token, routerProvider: raw.RouterProvider,
		models:      make(map[string]model, len(raw.Models)),
		idleTimeout: settings.idle, concurrency: settings.limit, headerWait: settings.headerWait, logLevel: settings.logLevel,
		managedFixed: raw.Runtime.ManagedFixedEndpoint, cacheDiag: raw.Runtime.CacheDiagnostics,
	}
	for id, entry := range raw.Models {
		route, ok := compiled[entry.Upstream]
		if id == "" || !ok {
			return nil, errors.New("empty model ID or missing upstream reference")
		}
		upstreamID := id
		if entry.UpstreamModel != nil {
			upstreamID = *entry.UpstreamModel
			if (route.mode != planMode && route.mode != codexMode) || modelLabel(upstreamID) == "" || modelLabel(id) == "" {
				return nil, errors.New("upstream_model requires a plan route and valid model IDs")
			}
		}
		var tier string
		if entry.ServiceTier != nil {
			tier = *entry.ServiceTier
		}
		if entry.AutoMode && classifier == nil {
			return nil, errors.New("model auto_mode requires auto_mode_classifier")
		}
		config.models[id] = model{autoMode: entry.AutoMode, upstreamModel: upstreamID, serviceTier: tier, upstream: route, label: entry.Upstream, displayName: entry.DisplayName}
	}
	keys := make(map[string]string, len(compiled))
	for name, entry := range compiled {
		keys[name] = entry.key
	}
	if classifier != nil {
		// An empty upstream label cannot occur in the configuration.
		keys[""] = classifier.key
	}
	snapshot, err := json.Marshal(struct {
		Config fileConfig
		Token  string
		Keys   map[string]string
	}{raw, token, keys})
	if err != nil {
		return nil, errors.New("cannot identify configuration snapshot")
	}
	config.fingerprint = sha256.Sum256(snapshot)
	return config, nil
}

func compileUpstream(configPath string, entry upstreamConfig) (*upstream, error) {
	messages, err := endpoint(entry.MessagesURL)
	if err != nil {
		return nil, err
	}
	var count *url.URL
	if entry.CountTokensURL != "" {
		count, err = endpoint(entry.CountTokensURL)
		if err != nil {
			return nil, err
		}
	}
	attempts, err := retryAttempts(entry.Retry)
	if err != nil {
		return nil, err
	}
	route := &upstream{messages: messages, count: count, mode: entry.Auth.Mode, attempts: attempts}
	if route.mode != planMode && entry.Auth.AccountDir != "" {
		return nil, errors.New("account_dir requires chatgpt_plan")
	}
	if route.mode != codexMode && (entry.Auth.CredentialFile != "" || entry.Auth.Credential != "" || entry.Auth.CodexHome != "") {
		return nil, errors.New("credential_file, credential and codex_home require codex_oauth")
	}
	if route.mode != authValarSSO && route.mode != authBearer && entry.Auth.GatewayBaseURL != "" {
		return nil, errors.New("gateway_base_url requires valar_sso or bearer")
	}
	switch route.mode {
	case planMode:
		route.accountDir, err = planAccountDir(configPath, entry, attempts)
	case codexMode:
		route.codex, err = codexSource(configPath, entry, attempts)
	case authValarSSO:
		route.valarFile, err = valarConfigPath(configPath, entry)
		route.valarGateway = entry.Auth.GatewayBaseURL != ""
	case authOAuth, authNone:
		if entry.Auth.KeyFile != "" {
			return nil, errors.New("auth mode forbids a key file")
		}
	case authBearer, authAPIKey:
		if entry.Auth.KeyFile == "" {
			return nil, errors.New("auth mode requires a key file")
		}
		if entry.Auth.GatewayBaseURL != "" {
			if err = validValarGateway(entry); err != nil {
				return nil, err
			}
			route.valarGateway = true
		}
		route.key, err = loadSecret(configPath, entry.Auth.KeyFile)
	default:
		return nil, errors.New("unsupported authentication mode")
	}
	if err != nil {
		return nil, err
	}
	return route, nil
}

// Store an absolute path because authorization is loaded when the request arrives.
func planAccountDir(configPath string, entry upstreamConfig, attempts int) (string, error) {
	if entry.MessagesURL != planEndpoint {
		return "", errors.New("chatgpt_plan requires the public OpenAI Responses endpoint")
	}
	if entry.Auth.AccountDir == "" || strings.ContainsRune(entry.Auth.AccountDir, '\x00') {
		return "", errors.New("chatgpt_plan requires a local account directory")
	}
	if entry.CountTokensURL != "" || entry.Auth.KeyFile != "" || attempts > 1 {
		return "", errors.New("chatgpt_plan forbids an API key, token-count endpoint or generation retries")
	}
	dir := entry.Auth.AccountDir
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(filepath.Dir(configPath), dir)
	}
	absolute, err := filepath.Abs(dir)
	if err != nil {
		return "", errors.New("cannot resolve ChatGPT account directory")
	}
	return absolute, nil
}

func codexSource(configPath string, entry upstreamConfig, attempts int) (*chatgpt.CodexSource, error) {
	if entry.MessagesURL != codexEndpoint {
		return nil, errors.New("codex_oauth requires the ChatGPT Codex Responses endpoint")
	}
	if entry.CountTokensURL != "" || entry.Auth.KeyFile != "" || attempts > 1 {
		return nil, errors.New("codex_oauth forbids an API key, token-count endpoint or generation retries")
	}
	if (entry.Auth.CredentialFile == "") == (entry.Auth.CodexHome == "") {
		return nil, errors.New("codex_oauth requires exactly one of credential_file or codex_home")
	}
	if entry.Auth.CodexHome != "" && entry.Auth.Credential != "" {
		return nil, errors.New("credential requires credential_file")
	}
	filePath := entry.Auth.CredentialFile
	if entry.Auth.CodexHome != "" {
		home, err := credentialPath(configPath, entry.Auth.CodexHome)
		if err != nil {
			return nil, err
		}
		filePath = filepath.Join(home, "auth.json")
	}
	filePath, err := credentialPath(configPath, filePath)
	if err != nil {
		return nil, err
	}
	source, err := chatgpt.NewCodexSource(filePath, entry.Auth.Credential)
	if err != nil {
		return nil, err
	}
	return source, nil
}

// credentialPath expands a leading ~/ and resolves a relative path from the
// configuration file. Home expansion is deliberate: profiles may name a Codex
// or Pi store outside the configuration directory.
func credentialPath(configPath, value string) (string, error) {
	if value == "" || strings.ContainsRune(value, '\x00') {
		return "", errors.New("invalid credential path")
	}
	switch {
	case value == "~" || strings.HasPrefix(value, "~/"):
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", errors.New("cannot resolve credential path")
		}
		value = filepath.Join(home, strings.TrimPrefix(strings.TrimPrefix(value, "~"), "/"))
	case !filepath.IsAbs(value):
		value = filepath.Join(filepath.Dir(configPath), value)
	}
	absolute, err := filepath.Abs(value)
	if err != nil {
		return "", errors.New("cannot resolve credential path")
	}
	return absolute, nil
}

func readConfig(path string) (fileConfig, error) {
	body, err := readPrivate(path, false, maxConfigBytes)
	if err != nil {
		return fileConfig{}, errors.New("configuration file is unavailable or unsafe")
	}
	if err = validateConfigJSON(body); err != nil {
		return fileConfig{}, err
	}
	var raw fileConfig
	if err = json.Unmarshal(body, &raw); err != nil {
		return fileConfig{}, errors.New("invalid configuration schema")
	}
	for _, entry := range raw.Upstreams {
		if entry.Auth.GatewayBaseURL != "" {
			privateBody, privateErr := readPrivate(path, true, maxConfigBytes)
			if privateErr != nil || !bytes.Equal(body, privateBody) {
				return fileConfig{}, errors.New("gateway configuration must be private")
			}
			break
		}
	}
	if raw.Version != 1 || (raw.Profile != personalProfile && raw.Profile != workProfile) {
		return fileConfig{}, errors.New("unsupported configuration version or profile")
	}
	host, port, err := net.SplitHostPort(raw.Listen)
	number, portErr := strconv.Atoi(port)
	if err != nil || portErr != nil || host != "127.0.0.1" || number < 1 || number > 65535 || strconv.Itoa(number) != port {
		return fileConfig{}, errors.New("listener must be 127.0.0.1 with an explicit nonzero port")
	}
	if raw.AccessTokenFile == "" || len(raw.Models) == 0 || len(raw.Upstreams) == 0 {
		return fileConfig{}, errors.New("configuration requires an access token, upstreams and models")
	}
	if raw.RouterProvider == "" {
		raw.RouterProvider = DefaultRouterProvider
	} else if !safeProviderName(raw.RouterProvider) {
		return fileConfig{}, errors.New("invalid router provider")
	}
	if _, err := runtimeSettings(raw.Runtime); err != nil {
		return fileConfig{}, err
	}
	for _, model := range raw.Models {
		if model.ServiceTier != nil && (raw.Upstreams[model.Upstream].Auth.Mode != codexMode || *model.ServiceTier != "priority") {
			return fileConfig{}, errors.New("service_tier requires a Codex route and the value priority")
		}
	}
	return raw, nil
}

func safeLabel(value string) bool {
	if value == "" || len(value) > 64 {
		return false
	}
	for _, ch := range value {
		if (ch < 'a' || ch > 'z') && (ch < 'A' || ch > 'Z') && (ch < '0' || ch > '9') && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

// safeProviderName accepts claude-model-router profile identifiers:
// a lowercase letter first, then lowercase letters, digits and hyphens, at most 64 characters.
func safeProviderName(value string) bool {
	if value == "" || len(value) > 64 || value[0] < 'a' || value[0] > 'z' {
		return false
	}
	for _, ch := range value {
		if (ch < 'a' || ch > 'z') && (ch < '0' || ch > '9') && ch != '-' {
			return false
		}
	}
	return true
}

func endpoint(value string) (*url.URL, error) {
	parsed, err := url.Parse(value)
	if err != nil || parsed.Opaque != "" || parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" || parsed.ForceQuery || parsed.Fragment != "" || strings.Contains(value, "#") || parsed.Path == "" {
		return nil, errors.New("invalid upstream endpoint")
	}
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !net.ParseIP(parsed.Hostname()).IsLoopback()) {
		return nil, errors.New("upstream requires HTTPS or literal loopback HTTP")
	}
	if port := parsed.Port(); port != "" {
		number, portErr := strconv.Atoi(port)
		if portErr != nil || number < 1 || number > 65535 {
			return nil, errors.New("invalid upstream port")
		}
	}
	return parsed, nil
}

func loadSecret(configPath, secretPath string) (string, error) {
	if !filepath.IsAbs(secretPath) {
		secretPath = filepath.Join(filepath.Dir(configPath), secretPath)
	}
	body, err := readPrivate(secretPath, true, maxSecretBytes)
	if err != nil {
		return "", errors.New("secret file is unavailable or unsafe")
	}
	value := string(body)
	if strings.HasSuffix(value, "\r\n") {
		value = strings.TrimSuffix(value, "\r\n")
	} else {
		value = strings.TrimSuffix(value, "\n")
	}
	if value == "" {
		return "", errors.New("secret must not be empty")
	}
	for _, ch := range value {
		if ch < 0x20 || ch == 0x7f || ch > 0x7e {
			return "", errors.New("secret must contain printable header bytes")
		}
	}
	return value, nil
}

// validateConfigJSON enforces exact field names; encoding/json alone accepts
// case-insensitive matches. The token walk also catches duplicate object keys.
func validateConfigJSON(body []byte) error {
	if !utf8.Valid(body) {
		return errors.New("configuration must be valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.UseNumber()
	value, err := jsonValue(decoder, 0)
	if err != nil {
		return errors.New("invalid or duplicate configuration JSON")
	}
	if _, err = decoder.Token(); !errors.Is(err, io.EOF) {
		return errors.New("configuration must contain one object")
	}
	root, ok := value.(map[string]any)
	if !ok || !onlyFields(root, "version", "profile", "listen", "access_token_file", "router_provider", "upstreams", "models", "runtime", "auto_mode_classifier") {
		return errors.New("unknown configuration fields")
	}
	if value, exists := root["runtime"]; exists {
		runtime, ok := value.(map[string]any)
		if !ok || !onlyFields(runtime, "idle_timeout", "max_inflight", "response_header_timeout", "log_level", "managed_fixed_endpoint", "cache_diagnostics") {
			return errors.New("unknown runtime fields")
		}
	}
	if value, exists := root["auto_mode_classifier"]; exists {
		classifier, ok := value.(map[string]any)
		if !ok || !onlyFields(classifier, "url", "model", "key_file", "api", "threshold") {
			return errors.New("unknown auto_mode_classifier fields")
		}
		if value, exists := classifier["api"]; exists {
			if api, typed := value.(string); !typed || api == "" {
				return errors.New("auto_mode_classifier.api must name a protocol")
			}
		}
		if threshold, exists := classifier["threshold"]; exists && threshold == nil {
			return errors.New("auto_mode_classifier.threshold must be a number")
		}
	}
	upstreams, ok := root["upstreams"].(map[string]any)
	if !ok {
		return errors.New("upstreams must be an object")
	}
	for _, v := range upstreams {
		entry, isObject := v.(map[string]any)
		if !isObject || !onlyFields(entry, "messages_url", "count_tokens_url", "auth", "retry") {
			return errors.New("unknown upstream fields")
		}
		if value, exists := entry["retry"]; exists {
			retry, isRetry := value.(map[string]any)
			if !isRetry || !onlyFields(retry, "max_attempts") {
				return errors.New("unknown retry fields")
			}
		}
		auth, isAuth := entry["auth"].(map[string]any)
		if !isAuth || !onlyFields(auth, "mode", "key_file", "account_dir", "credential_file", "credential", "codex_home", "gateway_base_url") {
			return errors.New("unknown authentication fields")
		}
	}
	models, ok := root["models"].(map[string]any)
	if !ok {
		return errors.New("models must be an object")
	}
	for _, v := range models {
		entry, isObject := v.(map[string]any)
		if !isObject || !onlyFields(entry, "upstream", "display_name", "upstream_model", "service_tier", "auto_mode") {
			return errors.New("unknown model fields")
		}
	}
	return nil
}

func onlyFields(object map[string]any, allowed ...string) bool {
	for key, value := range object {
		found := false
		for _, field := range allowed {
			if key == field {
				found = true
				break
			}
		}
		if !found || value == nil {
			return false
		}
	}
	return true
}

func jsonValue(decoder *json.Decoder, depth int) (any, error) {
	if depth > 100 {
		return nil, errors.New("JSON nesting limit")
	}
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delimiter, ok := token.(json.Delim)
	if !ok {
		return token, nil
	}
	switch delimiter {
	case '{':
		object := make(map[string]any)
		for decoder.More() {
			keyToken, keyErr := decoder.Token()
			if keyErr != nil {
				return nil, keyErr
			}
			key, isString := keyToken.(string)
			if !isString {
				return nil, errors.New("invalid object key")
			}
			if _, exists := object[key]; exists {
				return nil, errors.New("duplicate object key")
			}
			object[key], err = jsonValue(decoder, depth+1)
			if err != nil {
				return nil, err
			}
		}
		if _, err = decoder.Token(); err != nil {
			return nil, err
		}
		return object, nil
	case '[':
		for decoder.More() {
			if _, err = jsonValue(decoder, depth+1); err != nil {
				return nil, err
			}
		}
		if _, err = decoder.Token(); err != nil {
			return nil, err
		}
		return []any{}, nil
	default:
		return nil, errors.New("invalid JSON delimiter")
	}
}
