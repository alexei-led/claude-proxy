package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
)

const managedEndpointFixture = `{"env":{"ANTHROPIC_BASE_URL":"https://private-gateway.invalid/secret"}}`

func TestClaudeLaunchPreflightCommandScope(t *testing.T) {
	const node = "node"
	const packagePath = "/fixture/node_modules/@anthropic-ai/claude-code/"
	for _, tc := range []struct {
		name, platform string
		command        []string
		wantCheck      bool
	}{
		{"direct", darwinOS, []string{testClientName, "-p", "hello"}, true},
		{"absolute", darwinOS, []string{"/fixture/bin/claude"}, true},
		{"relative", darwinOS, []string{"./bin/claude"}, true},
		{"native", darwinOS, []string{"/fixture/.local/share/claude/versions/2.1.332"}, true},
		{"node-wrapper", darwinOS, []string{"/fixture/bin/node", packagePath + "cli-wrapper.cjs"}, true},
		{"node-cli", darwinOS, []string{node, packagePath + "cli.js"}, true},
		{"bun-cli", darwinOS, []string{"bun", packagePath + "cli.js", "-p"}, true},
		{"node-terminator", darwinOS, []string{node, "--", packagePath + "cli.js"}, true},
		{"empty", darwinOS, nil, false},
		{"generic-client", darwinOS, []string{"other-client", "claude"}, false},
		{"unknown-native", darwinOS, []string{"/fixture/bin/2.1.332"}, false},
		{"non-version-native-file", darwinOS, []string{"/fixture/.local/share/claude/versions/README"}, false},
		{"shell-wrapper", darwinOS, []string{"sh", "-c", "claude"}, false},
		{"generic-script", darwinOS, []string{node, "/fixture/cli.js", packagePath + "cli.js"}, false},
		{"package-prefix", darwinOS, []string{node, packagePath + "other/cli.js"}, false},
		{"node-expression", darwinOS, []string{node, "-e", "console.log(1)", packagePath + "cli.js"}, false},
		{"package-runner", darwinOS, []string{"npx", "@anthropic-ai/claude-code"}, false},
		{"linux", "linux", []string{testClientName}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := checkClaudeLaunch(t.Context(), tc.platform, tc.command, testBaseURL, func(_ context.Context, expected string) error {
				calls++
				if expected != testBaseURL {
					t.Fatal("wrong expected URL supplied to the managed preferences check")
				}
				return errManagedClaudeOverride
			})
			if tc.wantCheck && (calls != 1 || !errors.Is(err, errManagedClaudeOverride)) || !tc.wantCheck && (calls != 0 || err != nil) {
				t.Fatalf("managed preferences checks = %d, error = %v, want check = %v", calls, err, tc.wantCheck)
			}
		})
	}
}

func TestClaudeManagedPreferences(t *testing.T) {
	const preferencesDir = "/fixture/Managed Preferences"
	const username = "fixture-user"
	userPath := filepath.Join(preferencesDir, username, claudeManagedPlist)
	devicePath := filepath.Join(preferencesDir, claudeManagedPlist)
	privateReadFailure := fmt.Errorf("cannot open private path: %w", os.ErrPermission)
	matching := fmt.Sprintf(`{"env":{"ANTHROPIC_BASE_URL":%q}}`, testBaseURL)
	for _, tc := range []struct {
		name, perUser, device, expected string
		userErr, deviceErr, wantErr     error
		wantFallback                    bool
	}{
		{name: "per-user override", perUser: managedEndpointFixture, device: matching, expected: testBaseURL, wantErr: errManagedClaudeOverride},
		{name: "per-user exact match", perUser: matching, device: managedEndpointFixture, expected: testBaseURL},
		{name: "per-user absent key wins", perUser: `{}`, device: managedEndpointFixture, expected: testBaseURL},
		{name: "unrelated fields ignored", perUser: `{"ANTHROPIC_BASE_URL":"private-value","hooks":{"env":{"ANTHROPIC_BASE_URL":"private-value"}},"env":{"EDITOR":"private-value","anthropic_base_url":"private-value","ANTHROPIC_AUTH_TOKEN":"private-value"}}`},
		{name: "empty value overrides", perUser: `{"env":{"ANTHROPIC_BASE_URL":""}}`, wantErr: errManagedClaudeOverride},
		{name: "exact match is not URL normalization", perUser: `{"env":{"ANTHROPIC_BASE_URL":"` + testBaseURL + `/"}}`, expected: testBaseURL, wantErr: errManagedClaudeOverride},
		{name: "run has no expected URL", perUser: matching, wantErr: errManagedClaudeOverride},
		{name: "per-user unreadable prevents fallback", userErr: privateReadFailure, device: matching, expected: testBaseURL, wantErr: errManagedClaudeUser},
		{name: "per-user malformed prevents fallback", perUser: `private-value`, device: matching, expected: testBaseURL, wantErr: errManagedClaudeUser},
		{name: "invalid root", perUser: `[]`, device: matching, wantErr: errManagedClaudeUser},
		{name: "invalid env", perUser: `{"env":[]}`, device: matching, wantErr: errManagedClaudeUser},
		{name: "invalid target value", perUser: `{"env":{"ANTHROPIC_BASE_URL":false}}`, device: matching, wantErr: errManagedClaudeUser},
		{name: "null target value", perUser: `{"env":{"ANTHROPIC_BASE_URL":null}}`, device: matching, wantErr: errManagedClaudeUser},
		{name: "device override", userErr: os.ErrNotExist, device: managedEndpointFixture, expected: testBaseURL, wantErr: errManagedClaudeOverride, wantFallback: true},
		{name: "device exact match", userErr: os.ErrNotExist, device: matching, expected: testBaseURL, wantFallback: true},
		{name: "device unreadable", userErr: os.ErrNotExist, deviceErr: privateReadFailure, wantErr: errManagedClaudeDevice, wantFallback: true},
		{name: "device malformed", userErr: os.ErrNotExist, device: `private-value`, wantErr: errManagedClaudeDevice, wantFallback: true},
		{name: "both absent", userErr: os.ErrNotExist, deviceErr: os.ErrNotExist, wantFallback: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			read := func(_ context.Context, path string) ([]byte, error) {
				paths = append(paths, path)
				switch path {
				case userPath:
					return []byte(tc.perUser), tc.userErr
				case devicePath:
					return []byte(tc.device), tc.deviceErr
				default:
					t.Fatalf("unexpected path %q", path)
					return nil, os.ErrNotExist
				}
			}
			err := checkClaudeManagedPreferences(t.Context(), preferencesDir, username, tc.expected, read)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			wantPaths := []string{userPath}
			if tc.wantFallback {
				wantPaths = append(wantPaths, devicePath)
			}
			if !slices.Equal(paths, wantPaths) {
				t.Fatalf("read paths = %q, want %q", paths, wantPaths)
			}
			if err != nil && (strings.Contains(err.Error(), "private-") || strings.Contains(err.Error(), testBaseURL) || strings.Contains(err.Error(), username)) {
				t.Fatal("error exposes a private value")
			}
		})
	}
}

func TestConnectClaudeManagedPreferencesBeforeCatalog(t *testing.T) {
	// A check that passes the preflight stops at the runtime guard, before the catalog.
	t.Setenv("XDG_RUNTIME_DIR", "not-absolute")
	var catalogCalls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		catalogCalls.Add(1)
		if r.Header.Get(localKeyHeader) != testLocalKey {
			t.Error("catalog request missing fixture key")
		}
		_, _ = io.WriteString(w, `{"data":[{"id":"native"}]}`)
	}))
	defer server.Close()
	path := writeClaudePreflightConfig(t, strings.TrimPrefix(server.URL, "http://"), false)
	args := []string{configFlag, path, "--", testClientName}
	preflight := fixtureClaudeLaunchPreflight(t, server.URL, managedEndpointFixture)
	environment, command, err := prepareConnect(t.Context(), args, nil, preflight)
	if !errors.Is(err, errManagedClaudeOverride) || environment != nil || command != nil || catalogCalls.Load() != 0 {
		t.Fatalf("error = %v, catalog calls = %d, launch prepared = %v", err, catalogCalls.Load(), command != nil)
	}

	matching := fmt.Sprintf(`{"env":{"ANTHROPIC_BASE_URL":%q}}`, server.URL)
	preflight = fixtureClaudeLaunchPreflight(t, server.URL, matching)
	environment, command, err = prepareConnect(t.Context(), args, nil, preflight)
	if err == nil || errors.Is(err, errManagedClaudeOverride) || environment != nil || command != nil || catalogCalls.Load() != 0 {
		t.Fatalf("matching URL: error = %v, catalog calls = %d, launch prepared = %v", err, catalogCalls.Load(), command != nil)
	}
}

func TestManagedRunClaudeManagedPreferencesBeforeStartup(t *testing.T) {
	// If startup happens before the preflight, its runtime guard returns an error without starting a broker.
	t.Setenv("XDG_RUNTIME_DIR", "not-absolute")
	for _, name := range []string{baseURLEnv, customHeadersEnv, "CLAUDE_CODE_OAUTH_TOKEN", "CLAUDE_CODE_USE_BEDROCK", "CLAUDE_CODE_USE_VERTEX", "CLAUDE_CODE_USE_FOUNDRY"} {
		t.Setenv(name, "")
	}
	const address = "127.0.0.1:43172"
	command := filepath.Join(t.TempDir(), testClientName)
	if err := os.WriteFile(command, []byte("#!/bin/sh\nexit 99\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// #nosec G302 -- Make the dummy fixture an executable for the client's lookup.
	if err := os.Chmod(command, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		fixed bool
		url   string
	}{
		{name: "ephemeral"},
		{name: "fixed", fixed: true, url: "http://" + address},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeClaudePreflightConfig(t, address, tc.fixed)
			preflight := fixtureClaudeLaunchPreflight(t, tc.url, managedEndpointFixture)
			if err := managedRun(t.Context(), []string{configFlag, path, "--", command}, preflight); !errors.Is(err, errManagedClaudeOverride) {
				t.Fatalf("error = %v, want %v", err, errManagedClaudeOverride)
			}
		})
	}
}

func fixtureClaudeLaunchPreflight(t *testing.T, wantURL, fixture string) launchPreflight {
	t.Helper()
	return func(ctx context.Context, command []string, expected string) error {
		if expected != wantURL {
			t.Fatal("launch did not pass the expected proxy destination to the check")
		}
		return checkClaudeLaunch(ctx, darwinOS, command, expected, func(ctx context.Context, expected string) error {
			return checkClaudeManagedPreferences(ctx, "/fixture", "fixture-user", expected, func(_ context.Context, path string) ([]byte, error) {
				if path != filepath.Join("/fixture", "fixture-user", claudeManagedPlist) {
					return nil, errors.New("unexpected fixture path")
				}
				return []byte(fixture), nil
			})
		})
	}
}

func writeClaudePreflightConfig(t *testing.T, address string, fixed bool) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "access"), []byte(testLocalKey), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "config.json")
	config := fmt.Sprintf(`{"version":1,"profile":"work","listen":%q,"access_token_file":"access","upstreams":{"native":{"messages_url":"https://example.invalid/v1/messages","auth":{"mode":"oauth_passthrough"}}},"models":{"native":{"upstream":"native"}},"runtime":{"managed_fixed_endpoint":%t}}`, address, fixed)
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}
