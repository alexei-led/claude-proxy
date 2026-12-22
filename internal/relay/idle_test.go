package relay

import (
	"bytes"
	"context"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// idleRelay serves testModel from upstream on a native or ChatGPT plan route.
func idleRelay(t *testing.T, plan bool, idle time.Duration, upstream http.HandlerFunc) (*Server, *httptest.Server, *bytes.Buffer) {
	t.Helper()
	fake := httptest.NewUnstartedServer(upstream)
	config := testConfig(t)
	if plan {
		fake.StartTLS()
		config = planConfig(t)
	} else {
		fake.Start()
		configureUpstream(t, config, fake.URL, authNone, false)
	}
	logs := &bytes.Buffer{}
	relay := NewServer(config, slog.New(slog.NewTextHandler(logs, nil)))
	relay.streamIdle = idle
	if plan {
		pool := x509.NewCertPool()
		pool.AddCert(fake.Certificate())
		relay.transport.TLSClientConfig.RootCAs = pool
		relay.transport.TLSClientConfig.ServerName = testTLSServerName
		relay.transport.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, fake.Listener.Addr().String())
		}
	}
	local := httptest.NewServer(relay)
	t.Cleanup(func() {
		local.Close()
		relay.transport.CloseIdleConnections()
		fake.Close()
	})
	return relay, local, logs
}

func planConfig(t *testing.T) *Config {
	t.Helper()
	dir := planRegistration(t, "dummy-plan")
	config, err := LoadConfig(configFixture(t, func(s string) string {
		return strings.NewReplacer(
			"http://127.0.0.1:12345/native/messages", planEndpoint,
			oauthFragment, `"mode":"chatgpt_plan","account_dir":"`+dir+`"`,
		).Replace(s)
	}))
	if err != nil {
		t.Fatal(err)
	}
	return config
}

func sendEvent(w http.ResponseWriter, data string) error {
	if _, err := io.WriteString(w, "data: "+data+"\n\n"); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

const (
	idleCreated = `{"type":"response.created","response":{"id":"r1","model":"exact-model"}}`
	idleOutput  = `{"type":"response.output_item.added","output_index":0,"item":{"type":"function_call","id":"fc","call_id":"call","name":"Read","arguments":""}}`
)

var idleStreamBody = strings.Replace(planBody, "{", `{"stream":true,`, 1)

func TestStreamIdleTimeout(t *testing.T) {
	const idle = 250 * time.Millisecond
	for _, tc := range []struct {
		name   string
		plan   bool
		events []string // sent before the upstream goes silent
		status int
	}{
		{"native messages", false, []string{`{}`}, http.StatusOK},
		{"plan mid-stream", true, []string{idleCreated, idleOutput}, http.StatusOK},
		{"plan before first event", true, nil, http.StatusGatewayTimeout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			relay, local, logs := idleRelay(t, tc.plan, idle, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_ = http.NewResponseController(w).Flush()
				for _, event := range tc.events {
					_ = sendEvent(w, event)
				}
				<-r.Context().Done()
			})
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			response, err := local.Client().Do(networkRequest(t, local.URL, messagesPath, idleStreamBody).WithContext(ctx))
			if err != nil {
				t.Fatal(err)
			}
			_, _ = io.Copy(io.Discard, response.Body)
			_ = response.Body.Close()
			if ctx.Err() != nil || response.StatusCode != tc.status {
				t.Fatalf("status=%d context=%v", response.StatusCode, ctx.Err())
			}
			local.Close() // waits for the handler, so the log line and slot are settled
			if len(relay.slots) != 0 || !strings.Contains(logs.String(), "failure_origin=transport failure_cause=idle_timeout") {
				t.Fatalf("slots=%d logs=%s", len(relay.slots), logs.String())
			}
		})
	}
}

func TestStreamOutlivesIdleTimeout(t *testing.T) {
	const idle, gap, gaps = 250 * time.Millisecond, 50 * time.Millisecond, 16
	for _, plan := range []bool{false, true} {
		t.Run(map[bool]string{false: "native messages", true: "plan"}[plan], func(t *testing.T) {
			_, local, _ := idleRelay(t, plan, idle, func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				w.Header().Set("Content-Type", "text/event-stream")
				_ = sendEvent(w, idleCreated)
				for range gaps {
					time.Sleep(gap)
					_ = sendEvent(w, `{"type":"response.in_progress"}`)
				}
				_ = sendEvent(w, `{"type":"response.completed","response":{"id":"r1","output":[{"type":"message","content":[{"type":"output_text","text":"done"}]}]}}`)
			})
			_, body := roundTrip(t, local.Client(), networkRequest(t, local.URL, messagesPath, idleStreamBody))
			want := "response.completed"
			if plan {
				want = "message_stop"
			}
			if !strings.Contains(string(body), want) {
				t.Fatalf("stream cut short: %s", body)
			}
		})
	}
}

func TestStalledClientReleasesSlot(t *testing.T) {
	upstreamDone := make(chan struct{})
	relay, local, _ := idleRelay(t, false, 250*time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		defer close(upstreamDone)
		_, _ = io.Copy(io.Discard, r.Body)
		chunk := bytes.Repeat([]byte("x"), 64<<10)
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	response, err := local.Client().Do(networkRequest(t, local.URL, messagesPath, testBody))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }() // never read
	select {
	case <-upstreamDone:
	case <-time.After(10 * time.Second):
		t.Fatal("stalled client kept the upstream request open")
	}
	local.Close()
	if len(relay.slots) != 0 {
		t.Fatal("slot not released")
	}
}
