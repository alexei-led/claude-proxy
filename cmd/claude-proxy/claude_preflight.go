package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	claudeManagedPlist      = "com.anthropic.claudecode.plist"
	maxClaudeManagedPlist   = 1 << 20
	claudeNativeVersionsDir = "/.local/share/claude/versions"
	darwinOS                = "darwin"
)

var (
	claudeNativeVersion      = regexp.MustCompile(`^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$`)
	errManagedClaudeOverride = errors.New("managed Claude Code preferences set env.ANTHROPIC_BASE_URL and can override the proxy connection; contact your macOS administrator")
	errManagedClaudeUser     = errors.New("cannot check Claude Code per-user managed preferences; contact your macOS administrator")
	errManagedClaudeDevice   = errors.New("cannot check Claude Code device managed preferences; contact your macOS administrator")
	errManagedClaudeInvalid  = errors.New("invalid Claude Code managed preferences")
)

type launchPreflight func(context.Context, []string, string) error

func preflightClaudeLaunch(ctx context.Context, command []string, expectedBaseURL string) error {
	return checkClaudeLaunch(ctx, runtime.GOOS, command, expectedBaseURL, checkCurrentClaudeManagedPreferences)
}

func checkClaudeLaunch(ctx context.Context, platform string, command []string, expectedBaseURL string, check func(context.Context, string) error) error {
	if platform != darwinOS || !isClaudeCodeCommand(command) {
		return nil
	}
	return check(ctx, expectedBaseURL)
}

func isClaudeCodeCommand(command []string) bool {
	if len(command) == 0 {
		return false
	}
	executable := filepath.Clean(command[0])
	switch filepath.Base(executable) {
	case "claude":
		return true
	case "node", "bun":
		args := command[1:]
		if len(args) > 0 && args[0] == "--" {
			args = args[1:]
		}
		if len(args) == 0 {
			return false
		}
		script := "/" + filepath.Clean(args[0])
		const claudePackage = "/@anthropic-ai/claude-code/"
		return strings.HasSuffix(script, claudePackage+"cli-wrapper.cjs") || strings.HasSuffix(script, claudePackage+"cli.js")
	default:
		return strings.HasSuffix("/"+filepath.Dir(executable), claudeNativeVersionsDir) && claudeNativeVersion.MatchString(filepath.Base(executable))
	}
}

func checkCurrentClaudeManagedPreferences(ctx context.Context, expectedBaseURL string) error {
	account, err := user.LookupId(strconv.Itoa(os.Geteuid()))
	if err != nil || account.Username == "" || account.Username == "." || account.Username == ".." || filepath.Base(account.Username) != account.Username {
		return errManagedClaudeUser
	}
	return checkClaudeManagedPreferences(ctx, "/Library/Managed Preferences", account.Username, expectedBaseURL, readClaudeManagedPreference)
}

// An empty expectedBaseURL means that the launcher does not know the final port yet.
func checkClaudeManagedPreferences(ctx context.Context, directory, username, expectedBaseURL string, read func(context.Context, string) ([]byte, error)) error {
	for _, source := range []struct {
		path        string
		unavailable error
	}{
		{filepath.Join(directory, username, claudeManagedPlist), errManagedClaudeUser},
		{filepath.Join(directory, claudeManagedPlist), errManagedClaudeDevice},
	} {
		body, err := read(ctx, source.path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return source.unavailable
		}
		endpoint, present, err := claudeManagedEndpoint(body)
		if err != nil {
			return source.unavailable
		}
		if present && (expectedBaseURL == "" || endpoint != expectedBaseURL) {
			return errManagedClaudeOverride
		}
		// A valid per-user plist wins even when the endpoint is absent.
		return nil
	}
	return nil
}

func claudeManagedEndpoint(body []byte) (string, bool, error) {
	var settings map[string]json.RawMessage
	if err := json.Unmarshal(body, &settings); err != nil || settings == nil {
		return "", false, errManagedClaudeInvalid
	}
	rawEnv, present := settings["env"]
	if !present {
		return "", false, nil
	}
	var env map[string]json.RawMessage
	if err := json.Unmarshal(rawEnv, &env); err != nil || env == nil {
		return "", false, errManagedClaudeInvalid
	}
	rawEndpoint, present := env[baseURLEnv]
	if !present {
		return "", false, nil
	}
	var endpoint *string
	if err := json.Unmarshal(rawEndpoint, &endpoint); err != nil || endpoint == nil {
		return "", false, errManagedClaudeInvalid
	}
	return *endpoint, true, nil
}

func readClaudeManagedPreference(ctx context.Context, path string) ([]byte, error) {
	// #nosec G304 -- Read only the fixed managed preference locations, using the system account name.
	file, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		// Only failure to open the plist can mean that the source is absent.
		return nil, err
	}
	defer func() { _ = file.Close() }()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxClaudeManagedPlist {
		return nil, errManagedClaudeInvalid
	}
	plist, err := io.ReadAll(io.LimitReader(file, maxClaudeManagedPlist+1))
	if err != nil || len(plist) > maxClaudeManagedPlist {
		return nil, errManagedClaudeInvalid
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, "/usr/bin/plutil", "-convert", "json", "-o", "-", "--", "-")
	command.Env = []string{}
	command.Stdin = bytes.NewReader(plist)
	body, err := command.Output()
	if err != nil {
		return nil, errManagedClaudeInvalid
	}
	return body, nil
}
