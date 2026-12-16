package ui

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/rs/zerolog"
	"golang.org/x/oauth2"

	"github.com/deweysasser/whisper-network/internal/auth"
	"github.com/deweysasser/whisper-network/internal/auth/oidc"
	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/server"
	"github.com/deweysasser/whisper-network/internal/store"
)

// Single sign-on (OIDC authorization-code flow with PKCE). GET
// /ui/oidc/start stores the attempt's state, nonce, PKCE verifier and
// return path under the sha256 of a random cookie value (wn_oidc) and sends
// the browser to the IdP; GET /ui/oidc/callback takes that row (single
// use), checks state, redeems the code, applies the required-claim gate
// and finds or creates the user (Ops.OIDCSignIn) before starting a session
// through the same StartSession as password sign-in.
//
// Never logged, audited or used as a label: the code, state, nonce,
// verifier, cookie value, tokens, subject and claim values (only a failed
// claim's name).

const (
	// oidcCookieName holds a random value whose sha256 keys the in-flight
	// sign-in (store.OIDCLogin). Scoped to /ui/oidc.
	oidcCookieName = "wn_oidc"
	oidcCookiePath = "/ui/oidc"
	// oidcLoginTTL is how long a started sign-in may take at the IdP.
	oidcLoginTTL = 10 * time.Minute
	// oidcCookieBytes is the cookie value's entropy.
	oidcCookieBytes = 32
	// fieldClaim names the required claim a refused sign-in lacked (its
	// name only, never its value).
	fieldClaim = "claim"
	// reasonUsernameExhausted is logged when a first sign-in finds no free
	// username; it is a server error, not a sign-in outcome.
	reasonUsernameExhausted = "username_exhausted"
)

// The sign-in methods: the method label of whisper_ui_logins_total.
const (
	loginPassword = string(server.MethodPassword)
	loginOIDC     = string(server.MethodOIDC)
)

// User-facing sign-in messages.
const (
	msgRateLimited    = "Too many sign-in attempts. Wait a minute and try again."
	msgBadCredentials = "Invalid username or password."
	msgPasswordOff    = "Password sign-in is turned off."
	msgSSOUnavailable = "Single sign-on is unavailable. Try again shortly."
	msgSSOExpired     = "That sign-in expired. Try again."
	msgSSOFailed      = "Sign-in failed. Try again."
	msgSSONotAllowed  = "Your account is not allowed to use this service."
)

// refusal is a refused sign-in: counted, logged as auth.denied and (unless
// noAudit) audited as auth.login_failed, then shown on the login page.
type refusal struct {
	method, outcome string
	status          int
	msg             string
	// user is the log's user field: set only when the account is known
	// (an OIDC identity already linked). auditAs is the username given to
	// Ops.LoginFailed, which names the target only if the user exists.
	user, auditAs string
	// noAudit skips the audit entry, for refusals anyone can trigger
	// without a limiter in front (rate limiting itself, callbacks without
	// a valid attempt): an audit row each would let a flood write to the
	// database.
	noAudit bool
	// fields adds event-specific log fields.
	fields func(*zerolog.Event)
}

// refuse records f and renders the login page with its message.
func (u *UI) refuse(w http.ResponseWriter, r *http.Request, f refusal, view loginView) {
	ip := u.srv.ClientIP(r)
	u.srv.Metrics().UILogin(f.method, f.outcome)
	ev := obs.Warn(&u.log, obs.EventAuthDenied).Str(obs.FieldMethod, f.method).Str(obs.FieldReason, f.outcome).
		Str(obs.FieldRemote, ip).Str(obs.FieldRoute, routeOf(r))
	if f.user != "" {
		ev = ev.Str(obs.FieldUser, f.user)
	}
	if f.fields != nil {
		f.fields(ev)
	}
	ev.Msg("sign-in refused")
	if !f.noAudit {
		if err := u.srv.Ops().LoginFailed(r.Context(), f.auditAs, ip, f.outcome); err != nil {
			u.fail(w, r, nil, err)
			return
		}
	}
	view.Error = f.msg
	u.render(w, r, nil, f.status, "login", "Sign in", view)
}

// handleOIDCStart begins a single sign-on: it stores the attempt and
// redirects to the IdP. Rate limited per client IP with password sign-in.
func (u *UI) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	p := u.srv.OIDC()
	if p == nil {
		u.fail(w, r, nil, errNotFound)
		return
	}
	next := safeNext(r.URL.Query().Get("next"))
	view := u.newLoginView(next)
	if !u.logins.Allow(u.srv.ClientIP(r)) {
		w.Header().Set("Retry-After", "60")
		u.refuse(w, r, refusal{method: loginOIDC, outcome: obs.LoginRateLimited, status: http.StatusTooManyRequests,
			msg: msgRateLimited, noAudit: true}, view)
		return
	}
	unavailable := refusal{method: loginOIDC, outcome: obs.LoginOIDCUnavailable,
		status: http.StatusServiceUnavailable, msg: msgSSOUnavailable}
	if !p.Ready() {
		u.refuse(w, r, unavailable, view)
		return
	}
	cookie, err := randomCookie()
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	state, err := auth.NewCSRFToken()
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	nonce, err := auth.NewCSRFToken()
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	verifier := oauth2.GenerateVerifier()
	authURL, err := p.AuthURL(state, nonce, verifier)
	if errors.Is(err, oidc.ErrUnavailable) {
		u.refuse(w, r, unavailable, view)
		return
	}
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	err = u.srv.Store().CreateOIDCLogin(r.Context(), store.OIDCLogin{ID: auth.HashToken(cookie), State: state,
		Nonce: nonce, Verifier: verifier, Next: next, ExpiresAt: u.srv.Now().Add(oidcLoginTTL)})
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	u.setOIDCCookie(w, cookie, int(oidcLoginTTL/time.Second))
	http.Redirect(w, r, authURL, http.StatusFound)
}

// handleOIDCCallback completes a single sign-on. The attempt is taken
// (deleted) and the cookie cleared whatever the outcome, so a callback URL
// can be used once. The return path is the one stored at start; a next on
// the callback's query is ignored.
func (u *UI) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	p := u.srv.OIDC()
	if p == nil {
		u.fail(w, r, nil, errNotFound)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	u.setOIDCCookie(w, "", -1)

	var attempt *store.OIDCLogin
	if c, err := r.Cookie(oidcCookieName); err == nil && c.Value != "" {
		switch l, err := u.srv.Store().TakeOIDCLogin(ctx, auth.HashToken(c.Value)); {
		case err == nil:
			attempt = l
		case !errors.Is(err, store.ErrNotFound):
			u.fail(w, r, nil, err)
			return
		}
	}
	view := u.newLoginView("/ui/")
	if attempt != nil {
		view.Next = safeNext(attempt.Next)
	}
	refuse := func(f refusal) { f.method = loginOIDC; u.refuse(w, r, f, view) }

	// Only a callback that consumed a valid attempt (started through the
	// rate-limited /ui/oidc/start) is audited: anyone can send the others,
	// and an audit row each would let them flood the database. They are
	// still counted and logged. A forged ?error= without a valid attempt
	// is just such a refusal.
	if attempt == nil || !u.srv.Now().Before(attempt.ExpiresAt) ||
		subtle.ConstantTimeCompare([]byte(q.Get("state")), []byte(attempt.State)) != 1 {
		refuse(refusal{outcome: obs.LoginOIDCState, status: http.StatusBadRequest, msg: msgSSOExpired, noAudit: true})
		return
	}
	if code := q.Get("error"); code != "" {
		// The IdP's error code and description are its own text, cut short.
		obs.Warn(&u.log, obs.EventOIDCIdPError).Str(obs.FieldOp, oidc.OpAuthorize).
			Str(obs.FieldError, oidc.IdPErrorText(code, q.Get("error_description"))).
			Msg("identity provider returned an error")
		refuse(refusal{outcome: obs.LoginOIDCIdPError, status: http.StatusBadRequest,
			msg: "Sign-in was cancelled or refused by " + u.srv.OIDCName() + "."})
		return
	}

	id, err := p.Exchange(ctx, q.Get("code"), attempt.Verifier, attempt.Nonce)
	if err != nil {
		f := exchangeRefusal(err)
		if f.outcome != obs.LoginOIDCUnavailable {
			f.msg = msgSSOFailed
		}
		refuse(f)
		return
	}

	if failed, ok := auth.MatchClaims(id.Claims, u.srv.OIDCRequire()); !ok {
		name := u.linkedUsername(ctx, id)
		refuse(refusal{outcome: obs.LoginOIDCClaim, status: http.StatusForbidden, msg: msgSSONotAllowed,
			user: name, auditAs: name, fields: func(ev *zerolog.Event) { ev.Str(fieldClaim, failed) }})
		return
	}

	user, created, err := u.srv.Ops().OIDCSignIn(ctx, id)
	switch {
	case errors.Is(err, server.ErrUserDisabled):
		name := u.linkedUsername(ctx, id)
		refuse(refusal{outcome: obs.LoginDisabled, status: http.StatusForbidden, msg: msgSSONotAllowed,
			user: name, auditAs: name})
		return
	case errors.Is(err, store.ErrConflict):
		// Every username candidate is taken. Not a refusal of the person:
		// a server error, with no sign-in outcome.
		u.log.Error().Err(err).Str(obs.FieldMethod, loginOIDC).Str(obs.FieldReason, reasonUsernameExhausted).
			Str(obs.FieldRoute, routeOf(r)).Str(obs.FieldRemote, u.srv.ClientIP(r)).
			Msg("single sign-on found no free username for a new account")
		u.fail(w, r, nil, &uiError{http.StatusInternalServerError, "Something went wrong."})
		return
	case err != nil:
		u.fail(w, r, nil, err)
		return
	}

	_, err = u.srv.StartSession(w, r, user, server.LoginInfo{Method: server.MethodOIDC, NewUser: created})
	if errors.Is(err, server.ErrBadCredentials) {
		// Disabled between OIDCSignIn and the session's transaction.
		refuse(refusal{outcome: obs.LoginDisabled, status: http.StatusForbidden, msg: msgSSONotAllowed,
			user: user.Username, auditAs: user.Username})
		return
	}
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	u.srv.Metrics().UILogin(loginOIDC, obs.LoginOK)
	http.Redirect(w, r, view.Next, http.StatusSeeOther)
}

// exchangeRefusal maps a failed Exchange to its outcome and status: 502
// when the IdP call failed, 400 when its answer was unacceptable. The
// logged error is oidc.Error's text, which holds no tokens or claim values.
func exchangeRefusal(err error) refusal {
	if errors.Is(err, oidc.ErrUnavailable) {
		return refusal{outcome: obs.LoginOIDCUnavailable, status: http.StatusServiceUnavailable, msg: msgSSOUnavailable}
	}
	f := refusal{outcome: obs.LoginOIDCExchange, status: http.StatusBadGateway}
	var oe *oidc.Error
	if !errors.As(err, &oe) {
		f.fields = func(ev *zerolog.Event) { ev.Str(obs.FieldError, "code exchange failed") }
		return f
	}
	if oe.Kind == obs.LoginOIDCToken {
		f.outcome, f.status = obs.LoginOIDCToken, http.StatusBadRequest
	}
	f.fields = func(ev *zerolog.Event) { ev.Str(obs.FieldOp, oe.Op).Str(obs.FieldError, oe.Error()) }
	return f
}

// linkedUsername returns the username linked to id's (issuer, subject), or
// "" if none, so a refusal names the account only when one exists.
func (u *UI) linkedUsername(ctx context.Context, id *oidc.Identity) string {
	var userID int64
	err := u.srv.Store().InTx(ctx, func(tx *store.Tx) error {
		ident, err := tx.IdentityBySubject(ctx, id.Issuer, id.Subject)
		if err != nil {
			return err
		}
		userID = ident.UserID
		return nil
	})
	if err == nil {
		var usr *store.User
		if usr, err = u.srv.Store().UserByID(ctx, userID); err == nil {
			return usr.Username
		}
	}
	if !errors.Is(err, store.ErrNotFound) {
		u.log.Error().Err(err).Msg("looking up the account of a refused single sign-on")
	}
	return ""
}

// setOIDCCookie sets wn_oidc for maxAge seconds; a negative maxAge clears
// it.
func (u *UI) setOIDCCookie(w http.ResponseWriter, value string, maxAge int) {
	http.SetCookie(w, &http.Cookie{Name: oidcCookieName, Value: value, Path: oidcCookiePath, MaxAge: maxAge,
		HttpOnly: true, Secure: u.srv.CookieSecure(), SameSite: http.SameSiteLaxMode})
}

// randomCookie returns oidcCookieBytes of randomness, base64url encoded.
func randomCookie() (string, error) {
	b := make([]byte, oidcCookieBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}
