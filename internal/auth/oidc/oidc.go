// Package oidc wraps OpenID Connect sign-in for the web UI: background
// discovery of the identity provider, the authorization URL (PKCE S256 and
// nonce), and the code exchange with ID-token verification. Discovery, JWKS
// and token verification are go-oidc's; this package adds timing, metrics
// and logging and never logs tokens, codes, state, nonce, verifier, secret,
// subject or claim values.
package oidc

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"
	"unicode/utf8"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/rs/zerolog"
	"golang.org/x/oauth2"

	"github.com/deweysasser/whisper-network/internal/obs"
)

// Operations. Discovery, exchange and userinfo are the op label of the IdP
// metrics; the op field of oidc.idp_error is one of discovery, exchange,
// userinfo or authorize (the IdP's ?error= on the redirect back, logged by
// the UI). OpVerify is used only in Error.Op.
const (
	OpDiscovery = "discovery"
	OpExchange  = "exchange"
	OpUserinfo  = "userinfo"
	OpAuthorize = "authorize"
	OpVerify    = "verify"
)

// IdP error kinds: the kind label of whisper_oidc_idp_errors_total, and the
// outcome of a failed discovery's oidc.provider log.
const (
	KindNetwork         = "network"
	KindHTTPStatus      = "http_status"
	KindInvalidResponse = "invalid_response"
)

// clientTimeout bounds every IdP HTTP call.
const clientTimeout = 10 * time.Second

// maxErrorText is the longest IdP error text that is logged.
const maxErrorText = 200

// maxErrorCode is the longest IdP error code that is logged.
const maxErrorCode = 64

// ErrUnavailable means discovery has not yet succeeded.
var ErrUnavailable = errors.New("oidc: identity provider not yet available")

// ErrMissingParam means AuthURL was called with an empty state, nonce or
// verifier.
var ErrMissingParam = errors.New("oidc: state, nonce and verifier are required")

// Config configures a Provider.
type Config struct {
	Issuer, ClientID, ClientSecret, RedirectURL string
	// Scopes requested; "openid" is always included, and nil means
	// openid, email, profile.
	Scopes []string
	// HTTPClient is used for IdP calls; nil means a default client. Its
	// timeout is capped at 10 s.
	HTTPClient *http.Client
}

// Identity is a verified sign-in.
type Identity struct {
	Issuer, Subject, Email string
	// EmailVerified is true when email_verified is true or the string
	// "true".
	EmailVerified           bool
	Name, PreferredUsername string
	// Claims holds the ID-token claims, plus userinfo claims for names the
	// token lacks.
	Claims map[string]any
}

// Error is a failed Exchange. Kind is obs.LoginOIDCExchange (the token or
// userinfo call failed) or obs.LoginOIDCToken (the response or ID token was
// unacceptable). Its text is a fixed description of the failure (or the
// IdP's error code and description) and holds no tokens, codes or claim
// values, so it is safe to log; Err, reachable with errors.As and
// errors.Is, may embed claim values and must not be logged.
type Error struct {
	Kind string
	Op   string
	Err  error
	// msg is the loggable text; empty means Err's text is itself safe.
	msg string
}

func (e *Error) Error() string {
	m := e.msg
	if m == "" && e.Err != nil {
		m = e.Err.Error()
	}
	return "oidc " + e.Op + ": " + e.Kind + ": " + m
}

func (e *Error) Unwrap() error { return e.Err }

// Provider is an OpenID Connect relying party. It is safe for concurrent
// use.
type Provider struct {
	cfg    Config
	client *http.Client
	log    zerolog.Logger
	m      *obs.Metrics
	tune   tuning
	state  atomic.Pointer[discovered]
	// done is closed when the discovery goroutine exits.
	done chan struct{}
}

type discovered struct {
	provider *gooidc.Provider
	verifier *gooidc.IDTokenVerifier
	oauth    oauth2.Config
}

// tuning holds the discovery retry schedule.
type tuning struct {
	initial, max time.Duration
	// errorAfter is how long discovery may keep failing before failures
	// log at error level.
	errorAfter time.Duration
}

var defaultTuning = tuning{initial: time.Second, max: time.Minute, errorAfter: 5 * time.Minute}

// New returns a Provider and starts discovery in the background, retrying
// with backoff (1 s doubling to 60 s) until it succeeds or ctx is cancelled.
// It sets whisper_oidc_provider_ready to 0 now and to 1 on success.
func New(ctx context.Context, cfg Config, log zerolog.Logger, m *obs.Metrics) *Provider {
	return newProvider(ctx, cfg, log, m, defaultTuning)
}

func newProvider(ctx context.Context, cfg Config, log zerolog.Logger, m *obs.Metrics, t tuning) *Provider {
	p := &Provider{
		cfg:    cfg,
		client: httpClient(cfg.HTTPClient),
		log:    log,
		m:      m,
		tune:   t,
		done:   make(chan struct{}),
	}
	m.SetOIDCReady(false)
	go p.discover(ctx)
	return p
}

// httpClient copies base (or a fresh client), caps its timeout and wraps its
// transport to record response status codes.
func httpClient(base *http.Client) *http.Client {
	c := &http.Client{}
	if base != nil {
		*c = *base
	}
	if c.Timeout <= 0 || c.Timeout > clientTimeout {
		c.Timeout = clientTimeout
	}
	tr := c.Transport
	if tr == nil {
		tr = http.DefaultTransport
	}
	c.Transport = statusTransport{tr}
	return c
}

// statusKey carries a *int that statusTransport fills with the response
// status, so a failed call can be classified even when the library's error
// does not expose it.
type statusKey struct{}

type statusTransport struct{ base http.RoundTripper }

func (s statusTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	resp, err := s.base.RoundTrip(r)
	if p, ok := r.Context().Value(statusKey{}).(*int); ok && resp != nil {
		*p = resp.StatusCode
	}
	return resp, err
}

// callCtx returns ctx carrying the IdP client and a status recorder.
func (p *Provider) callCtx(ctx context.Context, status *int) context.Context {
	return context.WithValue(gooidc.ClientContext(ctx, p.client), statusKey{}, status)
}

// classify sorts a failed IdP call by the HTTP status it got: none is a
// network failure, non-2xx a status error, else the response was bad.
func classify(status int) string {
	switch {
	case status == 0:
		return KindNetwork
	case status < 200 || status > 299:
		return KindHTTPStatus
	default:
		return KindInvalidResponse
	}
}

func (p *Provider) discover(ctx context.Context) {
	defer close(p.done)
	delay := p.tune.initial
	var firstFail time.Time
	for attempt := 1; ; attempt++ {
		var status int
		start := time.Now()
		prov, err := gooidc.NewProvider(p.callCtx(ctx, &status), p.cfg.Issuer)
		d := time.Since(start)
		if ctx.Err() != nil {
			return
		}
		p.m.OIDCIdP(OpDiscovery, d)
		if err == nil {
			p.state.Store(&discovered{
				provider: prov,
				verifier: prov.Verifier(&gooidc.Config{ClientID: p.cfg.ClientID}),
				oauth: oauth2.Config{
					ClientID:     p.cfg.ClientID,
					ClientSecret: p.cfg.ClientSecret,
					RedirectURL:  p.cfg.RedirectURL,
					Endpoint:     prov.Endpoint(),
					Scopes:       scopes(p.cfg.Scopes),
				},
			})
			p.m.SetOIDCReady(true)
			obs.Info(&p.log, obs.EventOIDCProvider).Str(obs.FieldIssuer, p.cfg.Issuer).
				Str(obs.FieldOutcome, obs.LoginOK).Int(obs.FieldAttempt, attempt).
				Int64(obs.FieldDurationMS, d.Milliseconds()).Msg("OIDC provider discovered")
			return
		}
		kind := classify(status)
		p.m.OIDCIdPError(OpDiscovery, kind)
		if firstFail.IsZero() {
			firstFail = start
		}
		logf := obs.Warn
		if time.Since(firstFail) >= p.tune.errorAfter {
			logf = obs.Error
		}
		ev := logf(&p.log, obs.EventOIDCProvider).Str(obs.FieldIssuer, p.cfg.Issuer).
			Str(obs.FieldOutcome, kind).Str(obs.FieldError, cut(err.Error())).
			Int(obs.FieldAttempt, attempt).Int64(obs.FieldDurationMS, d.Milliseconds())
		if status != 0 {
			ev = ev.Int(obs.FieldStatus, status)
		}
		ev.Msg("OIDC discovery failed; retrying")

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		delay = min(delay*2, p.tune.max)
	}
}

// scopes returns the requested scopes with "openid" first and no
// duplicates; nil means openid, email, profile.
func scopes(in []string) []string {
	if len(in) == 0 {
		in = []string{"email", "profile"}
	}
	out := []string{gooidc.ScopeOpenID}
	seen := map[string]bool{gooidc.ScopeOpenID: true}
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// Ready reports whether discovery has succeeded.
func (p *Provider) Ready() bool { return p.state.Load() != nil }

// Wait blocks until the background discovery goroutine has exited: after
// discovery succeeds, or once the context given to New is cancelled.
func (p *Provider) Wait() { <-p.done }

// AuthURL returns the IdP authorization URL for one sign-in attempt, with
// the S256 PKCE challenge of verifier and the nonce. It returns
// ErrMissingParam if any argument is empty, and ErrUnavailable before
// discovery succeeds.
func (p *Provider) AuthURL(state, nonce, verifier string) (string, error) {
	if state == "" || nonce == "" || verifier == "" {
		return "", ErrMissingParam
	}
	d := p.state.Load()
	if d == nil {
		return "", ErrUnavailable
	}
	return d.oauth.AuthCodeURL(state, gooidc.Nonce(nonce), oauth2.S256ChallengeOption(verifier)), nil
}

// Exchange redeems code with the PKCE verifier, verifies the ID token
// (signature, issuer, audience, expiry) and its nonce, and adds userinfo
// claims when the IdP advertises the endpoint. Failures are *Error, or
// ErrUnavailable before discovery succeeds.
func (p *Provider) Exchange(ctx context.Context, code, verifier, nonce string) (*Identity, error) {
	d := p.state.Load()
	if d == nil {
		return nil, ErrUnavailable
	}

	var status int
	start := time.Now()
	tok, err := d.oauth.Exchange(p.callCtx(ctx, &status), code, oauth2.VerifierOption(verifier))
	p.m.OIDCIdP(OpExchange, time.Since(start))
	if err != nil {
		return nil, p.exchangeError(err, status)
	}
	rawID, _ := tok.Extra("id_token").(string)
	if rawID == "" {
		p.idpError(OpExchange, KindInvalidResponse, "token response has no id_token", status)
		return nil, &Error{Kind: obs.LoginOIDCToken, Op: OpExchange, Err: errors.New("token response has no id_token")}
	}

	idt, err := d.verifier.Verify(gooidc.ClientContext(ctx, p.client), rawID)
	if err != nil {
		msg := "id token verification failed"
		var exp *gooidc.TokenExpiredError
		if errors.As(err, &exp) {
			msg = "id token expired"
		}
		return nil, &Error{Kind: obs.LoginOIDCToken, Op: OpVerify, Err: err, msg: msg}
	}
	if nonce == "" || subtle.ConstantTimeCompare([]byte(idt.Nonce), []byte(nonce)) != 1 {
		return nil, &Error{Kind: obs.LoginOIDCToken, Op: OpVerify, Err: errors.New("nonce mismatch")}
	}
	claims := map[string]any{}
	if err := idt.Claims(&claims); err != nil {
		return nil, &Error{Kind: obs.LoginOIDCToken, Op: OpVerify, Err: fmt.Errorf("decode claims: %w", err), msg: "id token claims do not decode"}
	}

	if d.provider.UserInfoEndpoint() != "" {
		extra, err := p.userinfo(ctx, d.provider, tok, idt.Subject)
		if err != nil {
			return nil, err
		}
		for k, v := range extra {
			if _, ok := claims[k]; !ok {
				claims[k] = v
			}
		}
	}

	str := func(k string) string { s, _ := claims[k].(string); return s }
	verified := false
	switch v := claims["email_verified"].(type) {
	case bool:
		verified = v
	case string:
		verified = v == "true"
	}
	return &Identity{
		Issuer:            idt.Issuer,
		Subject:           idt.Subject,
		Email:             str("email"),
		EmailVerified:     verified,
		Name:              str("name"),
		PreferredUsername: str("preferred_username"),
		Claims:            claims,
	}, nil
}

// userinfo fetches userinfo claims and checks they are for subject. A
// failed call (network, HTTP status, undecodable claims) is an IdP failure,
// Kind obs.LoginOIDCExchange, and refuses the sign-in: the required-claim
// gate may depend on userinfo claims. A subject mismatch is Kind
// obs.LoginOIDCToken.
func (p *Provider) userinfo(ctx context.Context, prov *gooidc.Provider, tok *oauth2.Token, subject string) (map[string]any, error) {
	var status int
	start := time.Now()
	ui, err := prov.UserInfo(p.callCtx(ctx, &status), oauth2.StaticTokenSource(tok))
	p.m.OIDCIdP(OpUserinfo, time.Since(start))
	if err != nil {
		kind := classify(status)
		// The library's error echoes the response body; log only the
		// class and status.
		msg := "userinfo request failed: " + kind
		p.idpError(OpUserinfo, kind, msg, status)
		return nil, &Error{Kind: obs.LoginOIDCExchange, Op: OpUserinfo, Err: err, msg: msg}
	}
	if ui.Subject != subject {
		const msg = "userinfo subject does not match the ID token"
		p.idpError(OpUserinfo, KindInvalidResponse, msg, status)
		return nil, &Error{Kind: obs.LoginOIDCToken, Op: OpUserinfo, Err: errors.New(msg)}
	}
	out := map[string]any{}
	if err := ui.Claims(&out); err != nil {
		p.idpError(OpUserinfo, KindInvalidResponse, "userinfo claims do not decode", status)
		return nil, &Error{Kind: obs.LoginOIDCExchange, Op: OpUserinfo, Err: fmt.Errorf("decode userinfo: %w", err), msg: "userinfo claims do not decode"}
	}
	return out, nil
}

// exchangeError logs and counts a failed token call and returns its *Error.
// The error text is rebuilt from the IdP's error code and description so
// it never carries the raw response body.
func (p *Provider) exchangeError(err error, status int) *Error {
	var re *oauth2.RetrieveError
	var text string
	if errors.As(err, &re) {
		if re.Response != nil {
			status = re.Response.StatusCode
		}
		code := re.ErrorCode
		if code == "" {
			code = "http_" + fmt.Sprint(status)
		}
		text = IdPErrorText(code, re.ErrorDescription)
	} else {
		text = cut(err.Error())
	}
	kind := classify(status)
	p.idpError(OpExchange, kind, text, status)
	return &Error{Kind: obs.LoginOIDCExchange, Op: OpExchange, Err: errors.New(text)}
}

// idpError counts an IdP failure and logs oidc.idp_error.
func (p *Provider) idpError(op, kind, text string, status int) {
	p.m.OIDCIdPError(op, kind)
	ev := obs.Warn(&p.log, obs.EventOIDCIdPError).Str(obs.FieldOp, op).Str(obs.FieldError, text)
	if status != 0 {
		ev = ev.Int(obs.FieldStatus, status)
	}
	ev.Msg("identity provider returned an error")
}

// IdPErrorText formats an IdP error for the oidc.idp_error log: the error
// code cut to 64 characters, plus the description cut to 200.
func IdPErrorText(code, description string) string {
	code = cutN(code, maxErrorCode)
	if description == "" {
		return code
	}
	return code + ": " + cut(description)
}

// cut returns the first 200 characters of s.
func cut(s string) string { return cutN(s, maxErrorText) }

func cutN(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}
