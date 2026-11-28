package chatgpt

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/coreos/go-oidc/v3/oidc"
	"github.com/google/uuid"
	"golang.org/x/oauth2"
)

const clientIDField = "client_id"
const initialClient = "dynamic_agent_client"

// Login obtains a distinct plan grant through the user's browser.
func Login(ctx context.Context, dir string, out io.Writer) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	var selected registration
	err := withRegistration(ctx, dir, true, func(f *os.File, s *registration) error {
		if s.Host == "" {
			s.Host = uuid.New().URN()
			if err := save(f, s); err != nil {
				return err
			}
		}
		selected = *s
		return nil
	})
	if err != nil {
		return err
	}
	return authorize(ctx, dir, &selected, out)
}
func authorize(ctx context.Context, dir string, s *registration, out io.Writer) error {
	listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp4", "127.0.0.1:0")
	if err != nil {
		return err
	}
	defer func() { _ = listener.Close() }()
	redirect := "http://" + listener.Addr().String() + "/auth/callback"
	state, nonce, verifier := rand.Text(), rand.Text(), oauth2.GenerateVerifier()
	id := s.Client
	if id == "" {
		id = initialClient
	}
	q := url.Values{
		"response_type": {"code"}, clientIDField: {id},
		"scope":    {"openid profile email offline_access resource.invoke " + planScope},
		"resource": {resource}, "redirect_uri": {redirect}, "ext_agent_host_id": {s.Host},
		"state": {state}, "nonce": {nonce}, "code_challenge_method": {"S256"},
		"code_challenge": {oauth2.S256ChallengeFromVerifier(verifier)},
	}
	if s.Client == "" {
		q.Set("agent_name_hint", "claude-proxy")
	}
	callback := make(chan url.Values, 1)
	server := &http.Server{MaxHeaderBytes: 16 << 10, ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Query()
		if r.Method != http.MethodGet || r.Host != listener.Addr().String() || r.URL.Path != "/auth/callback" || p.Get("state") != state {
			http.Error(w, "Invalid callback", http.StatusBadRequest)
			return
		}
		select {
		case callback <- p:
		default:
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		_, _ = io.WriteString(w, "Return to claude-proxy to finish sign-in.")
	})}
	defer func() { _ = server.Close() }()
	go func() { _ = server.Serve(listener) }()
	_, err = fmt.Fprintln(out, "Continue with ChatGPT:", issuer+"/api/accounts/authorize?"+q.Encode())
	if err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case p := <-callback:
		if p.Get("error") != "" || p.Get("code") == "" {
			return ErrLogin
		}
		issued := p.Get(clientIDField)
		if issued == "" {
			issued = s.Client
		}
		if !strings.HasPrefix(issued, "oaiapp_") || (s.Client != "" && s.Client != issued) {
			return ErrLogin
		}
		t, err := exchange(ctx, url.Values{grantTypeField: {"authorization_code"}, clientIDField: {issued}, "code": {p.Get("code")}, "code_verifier": {verifier}, "redirect_uri": {redirect}})
		if err != nil {
			return err
		}
		return acceptRegistration(ctx, dir, s, issued, nonce, t)
	}
}

func acceptRegistration(ctx context.Context, dir string, s *registration, issued, nonce string, t tokenResponse) error {
	ctx = oidc.ClientContext(ctx, client)
	verifier := oidc.NewVerifier(issuer, oidc.NewRemoteKeySet(ctx, issuer+"/.well-known/jwks.json"), &oidc.Config{ClientID: issued})
	identity, err := verifier.Verify(ctx, t.ID)
	if err != nil || identity.Nonce != nonce || identity.Subject == "" || (s.Subject != "" && s.Subject != identity.Subject) {
		return errors.New("ChatGPT identity verification failed")
	}
	if identity.AccessTokenHash != "" && identity.VerifyAccessToken(t.Access) != nil {
		return errors.New("ChatGPT access token identity mismatch")
	}
	s.Client = issued
	s.Subject = identity.Subject
	granted := slices.Contains(strings.Fields(t.Scope), planScope)
	if granted {
		if !t.renewable() {
			return ErrLogin
		}
		s.apply(t)
	} else {
		// Keep the validated client/account binding for re-consent. A previous
		// grant for the same account must no longer authorize plan traffic.
		*s = registration{Host: s.Host, Client: issued, Subject: identity.Subject}
	}
	err = withRegistration(ctx, dir, true, func(f *os.File, current *registration) error {
		if current.Host != s.Host || (current.Client != "" && (current.Client != issued || current.Subject != identity.Subject)) {
			return errors.New("account registration changed during sign-in")
		}
		return save(f, s)
	})
	if err != nil {
		return err
	}
	if !granted {
		return errors.New("ChatGPT plan permission was not granted")
	}
	return nil
}
