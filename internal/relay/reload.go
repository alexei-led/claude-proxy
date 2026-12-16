package relay

import (
	"context"
	"errors"
	"net"
	"net/http"
	"sync"
)

// ReloadableServer keeps the HTTP server and listener while replacing an idle
// relay. Each admitted handler uses exactly one immutable relay snapshot.
type ReloadableServer struct {
	gate      sync.RWMutex
	current   *Server
	stopStats func()
}

// NewReloadableServer starts reporting for the initial relay snapshot.
func NewReloadableServer(ctx context.Context, initial *Server) *ReloadableServer {
	return &ReloadableServer{current: initial, stopStats: initial.startStats(ctx)}
}

func (s *ReloadableServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.gate.RLock()
	defer s.gate.RUnlock()
	s.current.ServeHTTP(w, r)
}

// ReplaceIfIdle refuses to disturb any request, including a live stream. The
// broker serializes replacement with stop, idle shutdown and registration.
func (s *ReloadableServer) ReplaceIfIdle(ctx context.Context, next *Server) bool {
	if !s.gate.TryLock() {
		return false
	}
	previous, stop := s.current, s.stopStats
	// A compatible reload keeps the relay's cache namespace and return marks
	// for connected clients.
	next.cacheSalt, next.marks = previous.cacheSalt, previous.marks
	s.current, s.stopStats = next, next.startStats(ctx)
	s.gate.Unlock()
	stop()
	previous.transport.CloseIdleConnections()
	return true
}

// Serve runs on the fixed endpoint until broker shutdown.
func (s *ReloadableServer) Serve(ctx context.Context, listener net.Listener) error {
	s.gate.RLock()
	config, logger := s.current.config, s.current.logger
	s.gate.RUnlock()
	if listener.Addr().String() != config.listen {
		return errors.New("listener must match the fixed loopback address")
	}
	return serveHTTP(ctx, listener, shutdownGrace, s, config, logger)
}

// Close retires the final snapshot after serving and control operations end.
func (s *ReloadableServer) Close() {
	s.stopStats()
	s.current.transport.CloseIdleConnections()
}
