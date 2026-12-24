package relay

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

var errRedirectRejected = errors.New("upstream redirect rejected")
var errUpgradeRejected = errors.New("upstream protocol upgrade rejected")

func transportCause(err error) string {
	var dns *net.DNSError
	var op *net.OpError
	var netErr net.Error
	var cert *tls.CertificateVerificationError
	var record tls.RecordHeaderError
	var unknown x509.UnknownAuthorityError
	switch {
	case errors.Is(err, errRedirectRejected):
		return "redirect_rejected"
	case errors.Is(err, errUpgradeRejected):
		return "upgrade_rejected"
	case errors.Is(err, context.DeadlineExceeded):
		return outcomeTimeout
	case errors.As(err, &netErr) && netErr.Timeout():
		return outcomeTimeout
	case errors.As(err, &cert), errors.As(err, &unknown), errors.As(err, &record):
		return "tls"
	case errors.As(err, &dns):
		return "dns"
	case errors.As(err, &op) && op.Op == reasonDial:
		return reasonDial
	default:
		return failureTransport
	}
}

func newTransport(limit int, headerWait time.Duration) *http.Transport {
	return &http.Transport{
		Proxy:                  nil,
		DialContext:            (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:    10 * time.Second,
		ResponseHeaderTimeout:  headerWait,
		ExpectContinueTimeout:  time.Second,
		IdleConnTimeout:        90 * time.Second,
		MaxIdleConns:           limit * 2,
		MaxIdleConnsPerHost:    limit,
		MaxConnsPerHost:        limit,
		MaxResponseHeaderBytes: maxHeaderBytes,
		DisableCompression:     true,
		ForceAttemptHTTP2:      true,
		// Probe an idle HTTP/2 connection so one that died silently (sleep, VPN switch)
		// is dropped in seconds, not after the response header timeout.
		HTTP2: &http.HTTP2Config{SendPingTimeout: 30 * time.Second, PingTimeout: 10 * time.Second},
	}
}

func (s *Server) proxy(route *upstream, target *url.URL) *httputil.ReverseProxy {
	var transport http.RoundTripper = idleTransport{s}
	if route.attempts > 1 {
		transport = &retrier{base: transport, attempts: route.attempts, delay: retryBaseDelay}
	}
	return &httputil.ReverseProxy{
		Transport:     safeguardTransport{transport},
		FlushInterval: -1,
		ErrorLog:      log.New(io.Discard, "", 0),
		Rewrite: func(pr *httputil.ProxyRequest) {
			// Do not SetURL: its path joining and query cleanup change this contract.
			destination := *target
			if !route.valarGateway {
				destination.RawQuery = pr.In.URL.RawQuery
				destination.ForceQuery = pr.In.URL.ForceQuery
			}
			pr.Out.URL = &destination
			pr.Out.Host = target.Host
			oauth, _ := oauthAuthorization(pr.In.Header)
			// Rewrite runs after hop-by-hop cleanup. Never reconstruct arbitrary
			// client headers on non-OAuth routes.
			pr.Out.Header = outboundHeaders(pr.Out.Header, route, oauth)
			if route.mode == authValarSSO {
				// Only the validated, request-local Valar session supplies these headers.
				session := pr.In.Context().Value(valarSessionKey{}).(valarSession)
				session.authorize(pr.Out.Header, !route.valarGateway)
			}
			if route.valarGateway {
				// Client copies of these were dropped above.
				for key, value := range valarGatewayRoute {
					pr.Out.Header.Set(key, value)
				}
			}
			pr.Out.GetBody = nil
			pr.Out.Trailer = nil
		},
		ModifyResponse: func(response *http.Response) error {
			if route.valarGateway && response.StatusCode >= 300 && response.StatusCode < 400 {
				return errRedirectRejected
			}
			if response.StatusCode == http.StatusSwitchingProtocols {
				return errUpgradeRejected
			}
			stripCredentials(response.Header)
			response.Header.Del("X-Relay-Request-Id")
			response.Trailer.Del("X-Relay-Request-Id")
			stripCredentials(response.Trailer)
			response.Body = &cleanTrailers{ReadCloser: response.Body, response: response}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if summary, ok := w.(*responseSummary); ok && r.Context().Err() == nil {
				if errors.Is(err, errSafeguardProtocol) {
					summary.failureOrigin, summary.failureCause = failureProvider, reviewInvalidProtocol
				} else {
					summary.failureOrigin, summary.failureCause = failureTransport, transportCause(err)
				}
			}
			status := http.StatusBadGateway
			var networkError net.Error
			switch {
			case r.Context().Err() != nil:
				// The client left; this is not an upstream failure.
				status = statusClientClosed
			case errors.As(err, &networkError) && networkError.Timeout():
				status = http.StatusGatewayTimeout
			}
			localError(w, status)
		},
	}
}

// Transport populates trailers at EOF, after ModifyResponse has run.
type cleanTrailers struct {
	io.ReadCloser
	response *http.Response
}

func (body *cleanTrailers) Read(buffer []byte) (int, error) {
	n, err := body.ReadCloser.Read(buffer)
	if err != nil {
		stripCredentials(body.response.Trailer)
		body.response.Trailer.Del("X-Relay-Request-Id")
	}
	return n, err
}
