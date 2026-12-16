package server

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"time"

	"golang.org/x/oauth2"

	"github.com/deweysasser/whisper-network/internal/auth"
	"github.com/deweysasser/whisper-network/internal/auth/oidc"
	"github.com/deweysasser/whisper-network/internal/store"
)

// The single sign-on flow (authorization code with PKCE), split so the UI
// keeps HTTP, cookies, rendering and the refusal metrics, logs and audit,
// and the server keeps the attempt state, the IdP and admission:
//
//	BeginOIDC        /ui/oidc/start: store the attempt, return the
//	                 cookie value and the IdP URL
//	TakeOIDCAttempt  /ui/oidc/callback: consume the attempt the cookie
//	                 names, if valid for the returned state
//	FinishOIDC       redeem the code and admit, find or create the user
//
// Never logged or returned in an error: the cookie value, state, nonce,
// verifier, code, tokens, subject and claim values.

// OIDCAttemptTTL is how long a started single sign-on may take at the IdP;
// the attempt cookie should live as long.
const OIDCAttemptTTL = 10 * time.Minute

// oidcCookieBytes is the attempt cookie value's entropy.
const oidcCookieBytes = 32

// Reasons of auth.error events (server-side sign-in failures, not
// refusals).
const (
	// ReasonUsernameExhausted: a first sign-in found no free username.
	ReasonUsernameExhausted = "username_exhausted"
	// ReasonUsernameLookup: naming the account of a refused sign-in failed.
	ReasonUsernameLookup = "username_lookup"
)

// ErrOIDCNotConfigured is returned by the OIDC flow methods when single
// sign-on is not configured (Config.OIDCIssuer is empty).
var ErrOIDCNotConfigured = errors.New("single sign-on is not configured")

// ErrNoOIDCAttempt is returned by TakeOIDCAttempt when the callback has no
// usable attempt: no cookie value, an unknown or already used one, an
// expired attempt, or a state that does not match.
var ErrNoOIDCAttempt = errors.New("no valid single sign-on attempt")

// OIDCEnabled reports whether single sign-on is configured.
func (s *Server) OIDCEnabled() bool { return s.oidc != nil }

// BeginOIDC starts a single sign-on attempt that returns to next (the
// caller has already made next safe). It generates state, nonce, PKCE
// verifier and a random cookie value, stores the attempt under the
// sha256 of the cookie value for OIDCAttemptTTL, and returns the cookie
// value and the IdP authorization URL. oidc.ErrUnavailable until
// discovery succeeds; ErrOIDCNotConfigured without OIDC.
func (s *Server) BeginOIDC(ctx context.Context, next string) (cookieValue, authURL string, err error) {
	if s.oidc == nil {
		return "", "", ErrOIDCNotConfigured
	}
	if !s.oidc.Ready() {
		return "", "", oidc.ErrUnavailable
	}
	cookieValue, err = randomToken()
	if err != nil {
		return "", "", err
	}
	state, err := auth.NewCSRFToken()
	if err != nil {
		return "", "", err
	}
	nonce, err := auth.NewCSRFToken()
	if err != nil {
		return "", "", err
	}
	verifier := oauth2.GenerateVerifier()
	authURL, err = s.oidc.AuthURL(state, nonce, verifier)
	if err != nil {
		return "", "", err
	}
	err = s.st.CreateOIDCLogin(ctx, store.OIDCLogin{ID: auth.HashToken(cookieValue), State: state,
		Nonce: nonce, Verifier: verifier, Next: next, ExpiresAt: s.now().Add(OIDCAttemptTTL)})
	if err != nil {
		return "", "", err
	}
	return cookieValue, authURL, nil
}

// OIDCAttempt is a consumed single sign-on attempt, for FinishOIDC.
type OIDCAttempt struct {
	// Next is the return path stored by BeginOIDC (not yet re-checked).
	Next            string
	nonce, verifier string
}

// TakeOIDCAttempt consumes (deletes) the attempt keyed by cookieValue and
// returns it if it is unexpired and state matches it (constant time). The
// attempt is used up whatever the outcome, so a callback URL works once.
// Every failure to find a usable attempt is ErrNoOIDCAttempt; other errors
// are the store's.
//
// The attempt is looked up on the reader pool first and taken (a write)
// only when it exists, so callbacks without a cookie or with an unknown
// one never take the write lock.
func (s *Server) TakeOIDCAttempt(ctx context.Context, cookieValue, state string) (*OIDCAttempt, error) {
	if s.oidc == nil {
		return nil, ErrOIDCNotConfigured
	}
	if cookieValue == "" {
		return nil, ErrNoOIDCAttempt
	}
	id := auth.HashToken(cookieValue)
	switch ok, err := s.st.OIDCLoginExists(ctx, id); {
	case err != nil:
		return nil, err
	case !ok:
		return nil, ErrNoOIDCAttempt
	}
	l, err := s.st.TakeOIDCLogin(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNoOIDCAttempt // taken meanwhile
	}
	if err != nil {
		return nil, err
	}
	if !s.now().Before(l.ExpiresAt) || subtle.ConstantTimeCompare([]byte(state), []byte(l.State)) != 1 {
		return nil, ErrNoOIDCAttempt
	}
	return &OIDCAttempt{Next: l.Next, nonce: l.Nonce, verifier: l.Verifier}, nil
}

// FinishOIDC redeems the authorization code of attempt a at the IdP,
// verifies the ID token, and admits and finds or creates the user
// (Ops.OIDCSignIn). It does not start a session.
//
// Errors: oidc.ErrUnavailable; *oidc.Error (Kind oidc.KindExchange or
// oidc.KindToken) for a failed exchange; *SignInRefused for a refused
// person; ErrNoFreeUsername; store.ErrInvalid without a code (refuse that
// before calling: the IdP is not asked).
func (s *Server) FinishOIDC(ctx context.Context, a *OIDCAttempt, code string) (user *store.User, created bool, err error) {
	if s.oidc == nil {
		return nil, false, ErrOIDCNotConfigured
	}
	if a == nil || code == "" {
		return nil, false, fmt.Errorf("%w: an attempt and an authorization code are required", store.ErrInvalid)
	}
	id, err := s.oidc.Exchange(ctx, code, a.verifier, a.nonce)
	if err != nil {
		return nil, false, err
	}
	return s.ops.OIDCSignIn(ctx, id)
}

// randomToken returns oidcCookieBytes of randomness, base64url encoded.
func randomToken() (string, error) {
	b := make([]byte, oidcCookieBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
