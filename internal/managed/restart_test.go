package managed

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexei-led/claude-proxy/internal/relay"
)

const (
	fixedClientArgument = "fixed-client-helper"
	oldProviderKey      = "dummy-provider-before-restart"
	newProviderKey      = "dummy-provider-after-restart"
)

type fixedClientReply struct {
	URL        string
	Body       string
	Connection string
	PID        int
	Status     int
}

func TestFixedEndpointClientHelper(t *testing.T) {
	if os.Args[len(os.Args)-1] != fixedClientArgument {
		return
	}
	base := os.Getenv("ANTHROPIC_BASE_URL")
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" {
		t.Fatal("test client requires a literal loopback URL")
	}
	headers := os.Getenv("ANTHROPIC_CUSTOM_HEADERS")
	replies := json.NewEncoder(os.Stdout)
	if err := replies.Encode(fixedClientReply{URL: base, PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	commands := bufio.NewScanner(os.Stdin)
	client := &http.Client{Transport: &http.Transport{}, Timeout: 10 * time.Second}
	defer client.CloseIdleConnections()
	for commands.Scan() {
		var connection string
		trace := &httptrace.ClientTrace{GotConn: func(info httptrace.GotConnInfo) { connection = info.Conn.LocalAddr().String() }}
		ctx := httptrace.WithClientTrace(t.Context(), trace)
		// #nosec G704 -- The test child accepts only the loopback URL validated above.
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/messages", strings.NewReader(commands.Text()))
		if err != nil {
			t.Fatal(err)
		}
		for line := range strings.SplitSeq(headers, "\n") {
			name, value, _ := strings.Cut(line, ":")
			req.Header.Add(name, strings.TrimSpace(value))
		}
		req.Header.Set("Content-Type", "application/json")
		// #nosec G704 -- This fixture sends only to the validated loopback endpoint.
		response, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if err := replies.Encode(fixedClientReply{Body: string(body), Status: response.StatusCode, Connection: connection}); err != nil {
			t.Fatal(err)
		}
	}
	if err := commands.Err(); err != nil {
		t.Fatal(err)
	}
}

type fixedClient struct {
	command *exec.Cmd
	input   io.WriteCloser
	replies *json.Decoder
}

func startFixedClient(t *testing.T, binary, path string) fixedClient {
	t.Helper()
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	// #nosec G204 -- Run the test-built CLI, execing this test's HTTP client subprocess.
	command := exec.CommandContext(t.Context(), binary, "run", "--config", path, "--", executable, "-test.run=^TestFixedEndpointClientHelper$", "--", fixedClientArgument)
	input, err := command.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := command.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	command.Stderr = os.Stderr
	if err := command.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = input.Close()
		if command.ProcessState == nil {
			_ = command.Process.Kill()
			_ = command.Wait()
		}
	})
	return fixedClient{command: command, input: input, replies: json.NewDecoder(output)}
}

func (c fixedClient) send(t *testing.T, body string) {
	t.Helper()
	if _, err := io.WriteString(c.input, body+"\n"); err != nil {
		t.Fatal(err)
	}
}

func (c fixedClient) receive(t *testing.T) fixedClientReply {
	t.Helper()
	var reply fixedClientReply
	if err := c.replies.Decode(&reply); err != nil {
		t.Fatal(err)
	}
	return reply
}

func readFixture(t *testing.T, path string) string {
	t.Helper()
	// #nosec G304 -- Read only this test's dummy files.
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

func writeFixture(t *testing.T, path, body string) {
	t.Helper()
	// #nosec G703 -- Change only this test's dummy files.
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func fixedFixture(t *testing.T, profile, key, upstream string) (string, *relay.Config) {
	t.Helper()
	path, _ := manualFixture(t)
	body := strings.NewReplacer(`"personal"`, strconv.Quote(profile), `"runtime":{`, `"runtime":{"managed_fixed_endpoint":true,`, `"mode":"none"`, `"mode":"bearer","key_file":"provider-key"`, "http://127.0.0.1:1", upstream).Replace(readFixture(t, path))
	writeFixture(t, path, body)
	writeFixture(t, filepath.Join(filepath.Dir(path), "provider-key"), oldProviderKey)
	writeFixture(t, filepath.Join(filepath.Dir(path), "access"), key)
	config, err := relay.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return path, config
}

func fixedControl(t *testing.T, binary, path, operation string, expectedError string) Info {
	t.Helper()
	// #nosec G204 -- Exercise the test process's private control socket only.
	output, err := exec.CommandContext(t.Context(), binary, operation, "--config", path).CombinedOutput()
	for _, secret := range []string{"dummy-local-key", oldProviderKey, newProviderKey} {
		if strings.Contains(string(output), secret) {
			t.Fatal("control output included a secret")
		}
	}
	if expectedError != "" {
		if err == nil || !strings.Contains(string(output), expectedError) {
			t.Fatalf("%s: expected %q, got %v: %s", operation, expectedError, err, output)
		}
		return Info{}
	}
	var info Info
	if err != nil || json.Unmarshal(output, &info) != nil {
		t.Fatalf("%s: %v: %s", operation, err, output)
	}
	return info
}

func TestFixedEndpointRestartKeepsClientConnectionAndLease(t *testing.T) {
	privateRuntime(t)
	binary := buildCLI(t)
	calls := make(chan string, 8)
	entered, release := make(chan struct{}), make(chan struct{})
	releaseStream := sync.OnceFunc(func() { close(release) })
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls <- r.Header.Get("Authorization")
		if r.Header.Get("X-Claude-Proxy-Key") != "" {
			t.Error("local key forwarded to fake provider")
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		if strings.Contains(string(body), `"stream":true`) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: first\n\n")
			if err := http.NewResponseController(w).Flush(); err != nil {
				t.Error(err)
			}
			close(entered)
			<-release
			_, _ = io.WriteString(w, "data: last\n\n")
			return
		}
		_, _ = io.WriteString(w, `{"type":"message"}`)
	}))
	defer upstream.Close()
	defer releaseStream()
	path, config := fixedFixture(t, "personal", "dummy-local-key", upstream.URL)
	client := startFixedClient(t, binary, path)
	initial := client.receive(t)
	if initial.PID != client.command.Process.Pid || initial.URL != "http://"+config.Listen() {
		t.Fatalf("unexpected client identity or URL: %+v", initial)
	}
	before := fixedControl(t, binary, path, operationStatus, "")
	if !before.FixedEndpoint || before.Mode != ModeManaged || before.Sessions != 1 {
		t.Fatalf("unexpected initial broker: %+v", before)
	}
	assertRejectedFixedEdits(t, binary, path, config.Listen(), before.Identity)
	client.send(t, `{"model":"native-model","stream":true}`)
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("stream did not reach fake provider")
	}
	writeFixture(t, filepath.Join(filepath.Dir(path), "provider-key"), newProviderKey)
	fixedControl(t, binary, path, operationRestart, "HTTP request is active")
	if status := fixedControl(t, binary, path, operationStatus, ""); status.Requests != 1 || status.Identity != before.Identity {
		t.Fatalf("restart disturbed live stream: %+v", status)
	}
	assertFixedRunRejected(t, binary, path)
	releaseStream()
	first := client.receive(t)
	if first.Status != http.StatusOK || first.Body != "data: first\n\ndata: last\n\n" {
		t.Fatalf("live stream interrupted: %+v", first)
	}
	waitForFixed(t, binary, path, func(info Info, err error) bool { return err == nil && info.Requests == 0 })
	after := fixedControl(t, binary, path, operationRestart, "")
	if after.Identity == before.Identity || after.PID != before.PID || after.Address != before.Address || after.Sessions != 1 || after.Uncertain {
		t.Fatalf("restart lost broker or session: before=%+v after=%+v", before, after)
	}
	time.Sleep(700 * time.Millisecond) // Outlast the 100ms idle window and two poll ticks.
	client.send(t, `{"model":"native-model"}`)
	second := client.receive(t)
	if second.Status != http.StatusOK || second.Connection != first.Connection || second.Connection == "" {
		t.Fatalf("same client did not reuse its original connection: first=%+v second=%+v", first, second)
	}
	assertProviderCalls(t, calls)
	secondClient := startClient(t, binary, path)
	if connection := clientConnection(t, secondClient); connection[0] != initial.URL {
		t.Fatalf("new run missed the serving fixed endpoint: %v", connection)
	}
	_ = secondClient.input.Close()
	_ = secondClient.command.Wait()
	waitForFixed(t, binary, path, func(info Info, err error) bool { return err == nil && info.Sessions == 1 })
	_ = client.input.Close()
	if err := client.command.Wait(); err != nil {
		t.Fatal(err)
	}
	waitForFixed(t, binary, path, func(_ Info, err error) bool { return err != nil })
	assertFixedLogRedacted(t, path)
}

func assertFixedLogRedacted(t *testing.T, path string) {
	t.Helper()
	loc, err := fixedLocation(path)
	if err != nil {
		t.Fatal(err)
	}
	log := readFixture(t, loc.log)
	for _, secret := range []string{"dummy-local-key", oldProviderKey, newProviderKey} {
		if strings.Contains(log, secret) {
			t.Fatal("broker log included a secret")
		}
	}
}

func assertRejectedFixedEdits(t *testing.T, binary, path, address, serving string) {
	t.Helper()
	original := readFixture(t, path)
	t.Run("invalid edit leaves serving profile", func(t *testing.T) {
		writeFixture(t, path, "{")
		defer writeFixture(t, path, original)
		fixedControl(t, binary, path, operationRestart, "invalid or duplicate configuration JSON")
		if info := fixedControl(t, binary, path, operationStatus, ""); info.Identity != serving {
			t.Fatalf("invalid edit replaced broker snapshot: %+v", info)
		}
		fixedControl(t, binary, path, operationStop, "rejected the control request")
	})
	t.Run("incompatible edits leave serving profile", func(t *testing.T) {
		defer writeFixture(t, path, original)
		for _, edited := range []string{
			strings.ReplaceAll(original, `"native-model"`, `"other-model"`),
			strings.ReplaceAll(original, address, "127.0.0.1:1"),
			strings.ReplaceAll(original, `"listen":`, `"router_provider":"other","listen":`),
		} {
			writeFixture(t, path, edited)
			fixedControl(t, binary, path, operationRestart, "must retain all serving model IDs")
		}
		writeFixture(t, path, strings.ReplaceAll(original, `"managed_fixed_endpoint":true,`, ""))
		fixedControl(t, binary, path, operationRestart, "requires a running managed fixed endpoint")
		assertFixedRunRejected(t, binary, path)
		writeFixture(t, path, original)
		token := filepath.Join(filepath.Dir(path), "access")
		writeFixture(t, token, "changed-local-key")
		defer writeFixture(t, token, "dummy-local-key")
		fixedControl(t, binary, path, operationRestart, "unchanged fixed mode")
	})
}

func assertFixedRunRejected(t *testing.T, binary, path string) {
	t.Helper()
	// #nosec G204 -- An edited test profile must not launch the dummy client before restart.
	output, err := exec.CommandContext(t.Context(), binary, "run", "--config", path, "--", "/bin/echo", "CLIENT EXECUTED").CombinedOutput()
	if err == nil || strings.Contains(string(output), "CLIENT EXECUTED") || !strings.Contains(string(output), "differs from the serving fixed endpoint") {
		t.Fatalf("run applied an unapproved edit: %v: %s", err, output)
	}
}

func assertProviderCalls(t *testing.T, calls <-chan string) {
	t.Helper()
	for _, want := range []string{"Bearer " + oldProviderKey, "Bearer " + newProviderKey} {
		select {
		case got := <-calls:
			if got != want {
				t.Fatal("wrong upstream key after restart")
			}
		default:
			t.Fatal("expected exactly one provider call per turn")
		}
	}
	select {
	case <-calls:
		t.Fatal("restart replayed a POST")
	default:
	}
}

func waitForFixed(t *testing.T, binary, path string, ready func(Info, error) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if info, err := cliStatus(t, binary, path); ready(info, err) {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("fixed broker did not reach the expected state")
}

func TestFixedEndpointRestartIsProfileScopedAndDoesNotAdoptPort(t *testing.T) {
	privateRuntime(t)
	binary := buildCLI(t)
	personalPath, personalConfig := fixedFixture(t, "personal", "dummy-local-key", "http://127.0.0.1:1")
	workPath, workConfig := fixedFixture(t, "work", "dummy-work-key", "http://127.0.0.1:1")
	personal := startClient(t, binary, personalPath)
	_ = clientConnection(t, personal)
	work := startClient(t, binary, workPath)
	_ = clientConnection(t, work)
	before := fixedControl(t, binary, workPath, operationStatus, "")
	if workConfig.Listen() == personalConfig.Listen() || before.Address != workConfig.Listen() {
		t.Fatalf("work endpoint does not own its selected address: %+v", before)
	}
	writeFixture(t, filepath.Join(filepath.Dir(personalPath), "provider-key"), newProviderKey)
	after := fixedControl(t, binary, personalPath, operationRestart, "")
	if after.PID == before.PID || after.Address == before.Address || after.Identity == before.Identity {
		t.Fatal("personal restart attached to work broker")
	}
	if info := fixedControl(t, binary, workPath, operationStatus, ""); info.PID != before.PID || info.Identity != before.Identity || info.Sessions != 1 {
		t.Fatalf("personal restart disturbed work broker: %+v", info)
	}
	client := &http.Client{Timeout: time.Second}
	defer client.CloseIdleConnections()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+workConfig.Listen()+"/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}
	request.Header.Set("X-Claude-Proxy-Key", "dummy-local-key")
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	_ = response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("work endpoint accepted personal token: %d", response.StatusCode)
	}
	assertFixedPortCollision(t, binary)
	for _, entry := range []struct {
		path   string
		client testClient
	}{{personalPath, personal}, {workPath, work}} {
		_ = entry.client.input.Close()
		_ = entry.client.command.Wait()
		waitForFixed(t, binary, entry.path, func(_ Info, err error) bool { return err != nil })
	}
}

func assertFixedPortCollision(t *testing.T, binary string) {
	t.Helper()
	port, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = port.Close() }()
	path, config := fixedFixture(t, "work", "dummy-collision-key", "http://127.0.0.1:1")
	writeFixture(t, path, strings.ReplaceAll(readFixture(t, path), config.Listen(), port.Addr().String()))
	fixedControl(t, binary, path, operationRestart, "no running fixed endpoint")
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	// #nosec G204 -- This test owns the unrelated listener and the test-built CLI.
	command := exec.CommandContext(ctx, binary, "run", "--config", path, "--", "/bin/echo", "CLIENT EXECUTED")
	if output, err := command.CombinedOutput(); err == nil || strings.Contains(string(output), "CLIENT EXECUTED") {
		t.Fatalf("launch adopted an unrelated port: %v: %s", err, output)
	}
	if err := port.(*net.TCPListener).SetDeadline(time.Now().Add(50 * time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	if connection, err := port.Accept(); err == nil {
		_ = connection.Close()
		t.Fatal("launch connected to an unverified listener")
	}
}

func TestFixedEndpointRestartDoesNotUpgradeBinary(t *testing.T) {
	privateRuntime(t)
	binary := buildCLI(t)
	path, _ := fixedFixture(t, "personal", "dummy-local-key", "http://127.0.0.1:1")
	client := startClient(t, binary, path)
	_ = clientConnection(t, client)
	before := fixedControl(t, binary, path, operationStatus, "")
	newBinary := filepath.Join(t.TempDir(), "claude-proxy")
	// #nosec G204 -- A second build changes this test's installed executable identity.
	build := exec.CommandContext(t.Context(), "go", "build", "-ldflags=-buildid=fixed-restart-upgrade-test", "-o", newBinary, "../../cmd/claude-proxy")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("replacement build: %v\n%s", err, output)
	}
	fixedControl(t, newBinary, path, operationRestart, "executable differs from the running broker")
	assertFixedRunRejected(t, newBinary, path)
	if after := fixedControl(t, newBinary, path, operationStatus, ""); after.PID != before.PID || after.Identity != before.Identity || after.Sessions != 1 {
		t.Fatalf("replacement binary disturbed the serving broker: %+v", after)
	}
	_ = client.input.Close()
	_ = client.command.Wait()
	waitForFixed(t, binary, path, func(_ Info, err error) bool { return err != nil })
}

func TestFixedEndpointManualServerCannotRestart(t *testing.T) {
	privateRuntime(t)
	binary := buildCLI(t)
	path, config := fixedFixture(t, "personal", "dummy-local-key", "http://127.0.0.1:1")
	manual := startManual(t, binary, path, config)
	client := startClient(t, binary, path)
	_ = clientConnection(t, client)
	fixedControl(t, binary, path, operationRestart, "requires a running managed fixed endpoint")
	if info := fixedControl(t, binary, path, operationStatus, ""); info.Mode != ModeManual || !info.FixedEndpoint || info.PID != manual.Process.Pid || info.Sessions != 1 {
		t.Fatalf("manual ownership changed: %+v", info)
	}
	_ = client.input.Close()
	_ = client.command.Wait()
	waitForFixed(t, binary, path, func(info Info, err error) bool { return err == nil && info.Sessions == 0 })
	fixedControl(t, binary, path, operationStop, "")
	if err := manual.Wait(); err != nil {
		t.Fatal(err)
	}
}
