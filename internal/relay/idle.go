package relay

import (
	"context"
	"io"
	"net/http"
	"sync/atomic"
	"time"
)

// streamIdleTimeout bounds one blocked read of an upstream body and one blocked
// write to the client. It is not a limit on the length of a stream.
const streamIdleTimeout = 10 * time.Minute

// errIdleTimeout is a net.Error, so a reply that has not started becomes a 504.
var errIdleTimeout error = idleError{}

type idleError struct{}

func (idleError) Error() string   { return "upstream response body idle" }
func (idleError) Timeout() bool   { return true }
func (idleError) Temporary() bool { return false }

// summaryKey carries the request's responseSummary to its upstream body.
type summaryKey struct{}

// idleTransport aborts a response body that delivers nothing for the idle limit.
type idleTransport struct{ server *Server }

func (t idleTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancel(req.Context())
	response, err := t.server.transport.RoundTrip(req.WithContext(ctx))
	if err != nil {
		cancel()
		return nil, err
	}
	// Canceling the request is the only way to unblock a Read: closing an
	// HTTP/1 body waits for the Read in progress.
	body := &idleBody{ReadCloser: response.Body, wait: t.server.streamIdle, cancel: cancel}
	body.summary, _ = ctx.Value(summaryKey{}).(*responseSummary)
	body.timer = time.AfterFunc(body.wait, func() {
		body.expired.Store(true)
		cancel()
	})
	body.timer.Stop()
	response.Body = body
	return response, nil
}

type idleBody struct {
	io.ReadCloser
	wait    time.Duration
	timer   *time.Timer
	expired atomic.Bool
	cancel  context.CancelFunc
	summary *responseSummary // used only by Read, on the handler goroutine
}

// Read runs the timer only while it waits for the upstream, so time spent
// writing to a slow client does not count.
func (b *idleBody) Read(buffer []byte) (int, error) {
	b.timer.Reset(b.wait)
	n, err := b.ReadCloser.Read(buffer)
	b.timer.Stop()
	if err != nil && b.expired.Load() {
		err = errIdleTimeout
		if b.summary != nil {
			b.summary.failureOrigin, b.summary.failureCause = failureTransport, "idle_timeout"
		}
	}
	return n, err
}

func (b *idleBody) Close() error {
	b.timer.Stop()
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}
