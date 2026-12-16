package ui

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/rs/zerolog"

	"github.com/deweysasser/whisper-network/internal/auth/oidc"
	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/server"
)

// Single sign-on (OIDC authorization-code flow with PKCE). GET
// /ui/oidc/start has the server store a new attempt (Server.BeginOIDC),
// sets the wn_oidc cookie to the value naming it and sends the browser to
// the IdP; GET /ui/oidc/callback consumes the attempt
// (Server.TakeOIDCAttempt), and the server redeems the code, applies the
// required-claim gate and finds or creates the user (Server.FinishOIDC)
// before the UI starts a session through the same StartSession as
// password sign-in. The UI keeps HTTP, cookies, rendering and each
// refusal's metric, log and audit entry.
//
// Never logged, audited or used as a label: the code, state, nonce,
// verifier, cookie value, tokens, subject and claim values (only a failed
// claim's name).

const (
	// oidcCookieName holds a random value whose sha256 keys the in-flight
	// sign-in. Scoped to oidcCookiePath.
	oidcCookieName = "wn_oidc"
	oidcCookiePath = "/ui/oidc"
	// oidcHostCookieName replaces oidcCookieName when cookies are Secure:
	// the __Host- prefix pins it to this host (no Domain), Secure and
	// Path=/, which the prefix requires.
	oidcHostCookieName = "__Host-wn_oidc"
	// unavailableRetry is the Retry-After, in seconds, of a 503 while the
	// IdP is not yet discovered.
	unavailableRetry = 5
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

// handleOIDCStart begins a single sign-on: the server stores the attempt
// and the browser is sent to the IdP. Rate limited per client IP with
// password sign-in.
func (u *UI) handleOIDCStart(w http.ResponseWriter, r *http.Request) {
	if !u.srv.OIDCEnabled() {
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
	cookie, authURL, err := u.srv.BeginOIDC(r.Context(), next)
	if errors.Is(err, oidc.ErrUnavailable) {
		u.refuse(w, r, unavailableRefusal(w), view)
		return
	}
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	u.setOIDCCookie(w, cookie, int(server.OIDCAttemptTTL.Seconds()))
	http.Redirect(w, r, authURL, http.StatusFound)
}

// unavailableRefusal sets Retry-After and returns the refusal shown while
// the IdP is not yet discovered.
func unavailableRefusal(w http.ResponseWriter) refusal {
	w.Header().Set("Retry-After", strconv.Itoa(unavailableRetry))
	return refusal{method: loginOIDC, outcome: obs.LoginOIDCUnavailable, status: http.StatusServiceUnavailable,
		msg: msgSSOUnavailable}
}

// handleOIDCCallback completes a single sign-on. The attempt is consumed
// and the cookie cleared whatever the outcome, so a callback URL can be
// used once. The return path is the one stored at start; a next on the
// callback's query is ignored.
func (u *UI) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	if !u.srv.OIDCEnabled() {
		u.fail(w, r, nil, errNotFound)
		return
	}
	ctx := r.Context()
	q := r.URL.Query()
	u.setOIDCCookie(w, "", -1)

	var cookie string
	if c, err := r.Cookie(u.oidcCookie()); err == nil {
		cookie = c.Value
	}
	view := u.newLoginView("/ui/")
	refuse := func(f refusal) { f.method = loginOIDC; u.refuse(w, r, f, view) }

	// Only a callback that consumed a valid attempt (started through the
	// rate-limited /ui/oidc/start) is audited: anyone can send the others,
	// and an audit row each would let them flood the database. They are
	// still counted and logged. A forged ?error= without a valid attempt
	// is just such a refusal.
	attempt, err := u.srv.TakeOIDCAttempt(ctx, cookie, q.Get("state"))
	if errors.Is(err, server.ErrNoOIDCAttempt) {
		refuse(refusal{outcome: obs.LoginOIDCState, status: http.StatusBadRequest, msg: msgSSOExpired, noAudit: true})
		return
	}
	if err != nil {
		u.fail(w, r, nil, err)
		return
	}
	view.Next = safeNext(attempt.Next)

	if code := q.Get("error"); code != "" {
		// The IdP's error code and description are its own text, cut short.
		obs.Warn(&u.log, obs.EventOIDCIdPError).Str(obs.FieldOp, oidc.OpAuthorize).
			Str(obs.FieldError, oidc.IdPErrorText(code, q.Get("error_description"))).
			Msg("identity provider returned an error")
		refuse(refusal{outcome: obs.LoginOIDCIdPError, status: http.StatusBadRequest, msg: msgSSOCancelled(u.srv.OIDCName())})
		return
	}
	code := q.Get("code")
	if code == "" {
		// Neither a code nor an error: a malformed redirect. Refused
		// without calling the IdP.
		refuse(refusal{outcome: obs.LoginOIDCToken, status: http.StatusBadRequest, msg: msgSSOFailed,
			fields: func(ev *zerolog.Event) { ev.Str(obs.FieldError, "callback has no authorization code") }})
		return
	}

	user, created, err := u.srv.FinishOIDC(ctx, attempt, code)
	var refused *server.SignInRefused
	switch {
	case errors.Is(err, oidc.ErrUnavailable):
		refuse(unavailableRefusal(w))
		return
	case errors.As(err, &refused):
		f := refusal{outcome: refused.Outcome, status: http.StatusForbidden, msg: msgSSONotAllowed,
			user: refused.Username, auditAs: refused.Username}
		if refused.Claim != "" {
			f.fields = func(ev *zerolog.Event) { ev.Str(obs.FieldClaim, refused.Claim) }
		}
		refuse(f)
		return
	case errors.Is(err, server.ErrNoFreeUsername):
		// Every username candidate is taken. Not a refusal of the person:
		// a server error, with no sign-in outcome.
		obs.Error(&u.log, obs.EventAuthError).Err(err).Str(obs.FieldMethod, loginOIDC).
			Str(obs.FieldReason, server.ReasonUsernameExhausted).Str(obs.FieldRoute, routeOf(r)).
			Str(obs.FieldRemote, u.srv.ClientIP(r)).Msg("single sign-on found no free username for a new account")
		u.fail(w, r, nil, &uiError{http.StatusInternalServerError, "Something went wrong."})
		return
	case err != nil:
		var oe *oidc.Error
		if errors.As(err, &oe) {
			refuse(exchangeRefusal(oe))
			return
		}
		u.fail(w, r, nil, err)
		return
	}

	_, err = u.srv.StartSession(w, r, user, server.LoginInfo{Method: server.MethodOIDC, NewUser: created})
	if errors.Is(err, server.ErrBadCredentials) {
		// Disabled between FinishOIDC and the session's transaction.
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

// msgSSOCancelled is the message for an IdP's error redirect.
func msgSSOCancelled(idp string) string { return "Sign-in was cancelled or refused by " + idp + "." }

// exchangeRefusal maps a failed exchange to its outcome and status: 502
// (oidc_exchange) when the IdP call failed, 400 (oidc_token) when its
// answer was unacceptable. The logged error is oidc.Error's text, which
// holds no tokens or claim values.
func exchangeRefusal(oe *oidc.Error) refusal {
	f := refusal{outcome: obs.LoginOIDCExchange, status: http.StatusBadGateway, msg: msgSSOFailed}
	if oe.Kind == oidc.KindToken {
		f.outcome, f.status = obs.LoginOIDCToken, http.StatusBadRequest
	}
	f.fields = func(ev *zerolog.Event) { ev.Str(obs.FieldOp, oe.Op).Str(obs.FieldError, oe.Error()) }
	return f
}

// oidcCookie is the attempt cookie's name: __Host-wn_oidc when cookies
// are Secure, else wn_oidc.
func (u *UI) oidcCookie() string {
	if u.srv.CookieSecure() {
		return oidcHostCookieName
	}
	return oidcCookieName
}

// setOIDCCookie sets the attempt cookie for maxAge seconds; a negative
// maxAge clears it. With Secure cookies it is __Host-wn_oidc on Path=/
// (the prefix's rule), else wn_oidc scoped to /ui/oidc.
func (u *UI) setOIDCCookie(w http.ResponseWriter, value string, maxAge int) {
	c := &http.Cookie{Name: oidcCookieName, Value: value, Path: oidcCookiePath, MaxAge: maxAge,
		HttpOnly: true, SameSite: http.SameSiteLaxMode}
	if u.srv.CookieSecure() {
		c.Name, c.Path, c.Secure = oidcHostCookieName, "/", true
	}
	http.SetCookie(w, c)
}
