package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const claudePreferenceXML = `<?xml version="1.0" encoding="UTF-8"?>
<plist version="1.0"><dict><key>env</key><dict>
<key>ANTHROPIC_BASE_URL</key><string>https://private-gateway.invalid/secret</string>
</dict></dict></plist>`

func TestReadClaudeManagedPreferencePlistFormats(t *testing.T) {
	for _, format := range []string{"xml1", "binary1"} {
		t.Run(format, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, claudeManagedPlist)
			// #nosec G204 -- Encode only a synthetic fixture with the system plist tool.
			encode := exec.CommandContext(t.Context(), "/usr/bin/plutil", "-convert", format, "-o", "-", "--", "-")
			encode.Stdin = strings.NewReader(claudePreferenceXML)
			fixture, err := encode.Output()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, fixture, 0o600); err != nil {
				t.Fatal(err)
			}
			err = checkClaudeManagedPreferences(t.Context(), dir, "fixture-user", testBaseURL, readClaudeManagedPreference)
			if !errors.Is(err, errManagedClaudeOverride) {
				t.Fatalf("device fixture error = %v, want %v", err, errManagedClaudeOverride)
			}
		})
	}
}

func TestReadClaudeManagedPreferenceDistinguishesMissingFromInvalid(t *testing.T) {
	dir := t.TempDir()
	missingPath := filepath.Join(dir, claudeManagedPlist)
	if _, err := readClaudeManagedPreference(t.Context(), missingPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing plist error = %v, want not found", err)
	}
	if err := os.WriteFile(missingPath, []byte("private-garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readClaudeManagedPreference(t.Context(), missingPath); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("corrupt plist error = %v, want invalid", err)
	}
}
