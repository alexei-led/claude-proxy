package relay

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const nativeReference = `"upstream":"native"`

const testRouterProvider = "model-proxy-glm"

func writeFixture(t *testing.T, name, value string, mode os.FileMode) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, []byte(value), mode); err != nil {
		t.Fatal(err)
	}
	return path
}

func configFixture(t *testing.T, edit func(string) string) string {
	t.Helper()
	key := writeFixture(t, "access", "dummy-personal-access\n", 0o600)
	body := `{"version":1,"profile":"personal","listen":"127.0.0.1:43171","access_token_file":"ACCESS","upstreams":{"native":{"messages_url":"http://127.0.0.1:12345/native/messages","auth":{"mode":"oauth_passthrough"}}},"models":{"exact-model":{"upstream":"native"}}}`
	body = strings.ReplaceAll(body, "ACCESS", key)
	if edit != nil {
		body = edit(body)
	}
	return writeFixture(t, "config.json", body, 0o600)
}

func TestRouterProviderDefaultsAndOverrides(t *testing.T) {
	defaults, err := LoadConfig(configFixture(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if defaults.RouterProvider() != DefaultRouterProvider {
		t.Fatalf("default provider = %q", defaults.RouterProvider())
	}
	custom := configFixture(t, func(body string) string {
		return strings.Replace(body, versionFragment, `"router_provider":"model-proxy-glm",`+versionFragment, 1)
	})
	loaded, err := LoadConfig(custom)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.RouterProvider() != testRouterProvider {
		t.Fatalf("configured provider = %q", loaded.RouterProvider())
	}
}

func TestConfig(t *testing.T) {
	cases := []struct {
		name, old, replacement string
		valid                  bool
	}{
		{"valid", "", "", true},
		{"unknown", versionFragment, `"unknown":1,"version":1`, false},
		{"case", `"version"`, `"Version"`, false},
		{"duplicate", versionFragment, `"version":1,"version":1`, false},
		{"duplicate nested", oauthFragment, `"mode":"none","mode":"oauth_passthrough"`, false},
		{"version", versionFragment, `"version":2`, false},
		{"profile", personalProfile, "other", false},
		{"remote listener", testHost, "0.0.0.0:43171", false},
		{"hostname listener", testHost, "localhost:43171", false},
		{"zero port", testHost, "127.0.0.1:0", false},
		{"http remote", "http://127.0.0.1:12345/native/messages", "http://example.invalid/v1/messages", false},
		{"url query", "/native/messages", "/native/messages?secret=bad", false},
		{"url userinfo", "http://127.0.0.1", "http://user@127.0.0.1", false},
		{"missing reference", nativeReference, `"upstream":"missing"`, false},
		{"native upstream model", nativeReference, `"upstream":"native","upstream_model":"gpt"`, false},
		{"empty id", "exact-model", "", false},
		{"invalid UTF8", "exact-model", "exact-\xff", false},
		{"duplicate model id", `"exact-model":{"upstream":"native"}`, `"exact-model":{"upstream":"native"},"exact-model":{"upstream":"native"}`, false},
		{"model field case", nativeReference, `"Upstream":"native"`, false},
		{"mode", "oauth_passthrough", "magic", false},
		{"inline secret", oauthFragment, `"mode":"bearer","key":"bad"`, false},
		{"contradiction", oauthFragment, `"mode":"oauth_passthrough","key_file":"unused"`, false},
		{"retry", urlFragment, `"retry":{"max_attempts":3},` + urlFragment, true},
		{"retry off", urlFragment, `"retry":{"max_attempts":1},` + urlFragment, true},
		{"retry zero", urlFragment, `"retry":{"max_attempts":0},` + urlFragment, false},
		{"retry too many", urlFragment, `"retry":{"max_attempts":6},` + urlFragment, false},
		{"retry empty", urlFragment, `"retry":{},` + urlFragment, false},
		{"retry unknown field", urlFragment, `"retry":{"max_attempts":2,"delay":"1s"},` + urlFragment, false},
		{"retry null", urlFragment, `"retry":null,` + urlFragment, false},
		{"header timeout", versionFragment, `"runtime":{"response_header_timeout":"30s"},"version":1`, true},
		{"header timeout too short", versionFragment, `"runtime":{"response_header_timeout":"500ms"},"version":1`, false},
		{"header timeout too long", versionFragment, `"runtime":{"response_header_timeout":"11m"},"version":1`, false},
		{"header timeout garbage", versionFragment, `"runtime":{"response_header_timeout":"soon"},"version":1`, false},
		{"router provider", versionFragment, `"router_provider":"model-proxy-glm","version":1`, true},
		{"router provider empty uses default", versionFragment, `"router_provider":"","version":1`, true},
		{"router provider uppercase", versionFragment, `"router_provider":"Model-Proxy","version":1`, false},
		{"router provider underscore", versionFragment, `"router_provider":"model_proxy","version":1`, false},
		{"router provider leading digit", versionFragment, `"router_provider":"1proxy","version":1`, false},
		{"router provider trailing hyphen", versionFragment, `"router_provider":"proxy-","version":1`, true},
		{"router provider too long", versionFragment, `"router_provider":"` + strings.Repeat("a", 65) + `","version":1`, false},
		{"router provider unknown field", versionFragment, `"routerProvider":"model-proxy","version":1`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := configFixture(t, func(body string) string {
				if tc.old == "" {
					return body
				}
				return strings.Replace(body, tc.old, tc.replacement, 1)
			})
			_, err := LoadConfig(path)
			if (err == nil) != tc.valid {
				t.Fatalf("valid=%v, error=%v", tc.valid, err)
			}
		})
	}
}

func TestPlanAccountConfig(t *testing.T) {
	const destination = "http://127.0.0.1:12345/native/messages"
	const auth = `"mode":"chatgpt_plan","account_dir":"accounts/personal"`
	for _, tc := range []struct{ name, old, value string }{
		{"positive", "", ""},
		{"alternate origin", planEndpoint, "https://example.invalid/v1/responses"},
		{"counting endpoint", urlFragment, `"count_tokens_url":"https://api.openai.com/count",` + urlFragment},
		{"retry", urlFragment, `"retry":{"max_attempts":2},` + urlFragment},
		{"key", auth, auth + `,"key_file":"secrets/key"`},
		{"missing account", auth, `"mode":"chatgpt_plan"`},
		{"wrong auth mode", planMode, authNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := configFixture(t, func(body string) string {
				body = strings.NewReplacer(oauthFragment, auth, destination, planEndpoint).Replace(body)
				if tc.old != "" {
					body = strings.Replace(body, tc.old, tc.value, 1)
				}
				return body
			})
			cfg, err := LoadConfig(path)
			if tc.old != "" {
				if err == nil {
					t.Fatal("accepted invalid plan configuration")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if dir := cfg.models[testModel].upstream.accountDir; dir != filepath.Join(filepath.Dir(path), "accounts/personal") {
				t.Errorf("unexpected account directory %s", dir)
			}
		})
	}
}
