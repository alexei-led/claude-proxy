package relay

import (
	"crypto/tls"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"
)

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
	var transport http.RoundTripper = s.transport
	if route.attempts > 1 {
		transport = &retrier{base: s.transport, attempts: route.attempts, delay: retryBaseDelay}
	}
	return &httputil.ReverseProxy{
		Transport:     transport,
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
				if route.valarGateway {
					pr.Out.Header.Set("X-Dci-Gw-Upstream", "valar")
					pr.Out.Header.Set("X-Valar-Completion-Window", "asap")
					pr.Out.Header.Set("X-Dci-Gw-Version", "v2")
				}
			}
			pr.Out.GetBody = nil
			pr.Out.Trailer = nil
		},
		ModifyResponse: func(response *http.Response) error {
			if route.valarGateway && response.StatusCode >= 300 && response.StatusCode < 400 {
				return errors.New("upstream redirect rejected")
			}
			if response.StatusCode == http.StatusSwitchingProtocols {
				return errors.New("upstream protocol upgrade rejected")
			}
			stripCredentials(response.Header)
			stripCredentials(response.Trailer)
			response.Body = &cleanTrailers{ReadCloser: response.Body, response: response}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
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
	}
	return n, err
}
