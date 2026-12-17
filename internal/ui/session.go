package ui

import (
	"errors"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"

	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/server"
	"github.com/deweysasser/whisper-network/internal/store"
)

// loginView is the login page's data.
type loginView struct {
	Username string
	Next     string
	Error    string
	// SSO is the single sign-on button's IdP name; empty when OIDC is not
	// configured.
	SSO string
	// Password shows the password form (password sign-in is enabled).
	Password bool
}

// newLoginView is the login page for return path next.
func (u *UI) newLoginView(next string) loginView {
	v := loginView{Next: next, Password: u.srv.PasswordLoginEnabled()}
	if u.srv.OIDCEnabled() {
		v.SSO = u.srv.OIDCName()
	}
	return v
}

// passwordChangeable reports whether user can change their password in
// the UI: they have one (not a single sign-on user) and password sign-in
// is enabled.
func (u *UI) passwordChangeable(user *store.User) bool {
	return user.PasswordHash != "" && u.srv.PasswordLoginEnabled()
}

// passwordView is the change-password page's data.
type passwordView struct {
	Forced bool
	Next   string
	Error  string
}

// handleLoginForm shows the login page, or skips it when the browser
// already has a session.
func (u *UI) handleLoginForm(w http.ResponseWriter, r *http.Request) {
	next := safeNext(r.URL.Query().Get("next"))
	if sess, _, err := u.srv.SessionFromRequest(r); err == nil && sess != nil {
		http.Redirect(w, r, next, http.StatusSeeOther)
		return
	}
	u.render(w, r, nil, http.StatusOK, "login", "Sign in", u.newLoginView(next))
}

// busyMessage is shown when password hashing is saturated.
const busyMessage = "The server is busy. Try again in a few seconds."

// renderIfBusy renders page with the busy message and a 503 (plus
// Retry-After) when err is the server's busy refusal, and reports whether
// it did.
func (u *UI) renderIfBusy(w http.ResponseWriter, r *http.Request, rc *reqCtx, err error, page, title string,
	setError func(string) any) bool {
	secs, ok := server.Busy(err)
	if !ok {
		return false
	}
	w.Header().Set("Retry-After", strconv.Itoa(secs))
	u.render(w, r, rc, http.StatusServiceUnavailable, page, title, setError(busyMessage))
	return true
}

// handleLogin checks credentials and starts a session. Failures say only
// that the username or password was wrong, and are logged as auth.denied
// (method password, reason the outcome) without the submitted values. When
// password sign-in is turned off, every attempt gets the same 403 before
// the rate limiter or any password check, so the answer reveals nothing
// about the credentials; only its audit entry is rate limited (the per-IP
// limiter), since anyone can send these.
func (u *UI) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBytes)
	next := safeNext(r.PostFormValue("next"))
	username := strings.TrimSpace(r.PostFormValue("username"))
	view := u.newLoginView(next)

	if !u.srv.PasswordLoginEnabled() {
		u.refuse(w, r, refusal{method: loginPassword, outcome: obs.LoginPasswordDisabled, status: http.StatusForbidden,
			msg: msgPasswordOff, auditAs: username, noAudit: !u.logins.Allow(u.srv.ClientIP(r))}, view)
		return
	}
	view.Username = username
	if !u.logins.Allow(u.srv.ClientIP(r)) {
		w.Header().Set("Retry-After", "60")
		u.refuse(w, r, refusal{method: loginPassword, outcome: obs.LoginRateLimited, status: http.StatusTooManyRequests,
			msg: msgRateLimited, noAudit: true}, view)
		return
	}
	user, err := u.srv.Login(r.Context(), username, r.PostFormValue("password"))
	if _, busy := server.Busy(err); busy {
		u.srv.Metrics().UILogin(loginPassword, obs.LoginBusy)
	}
	if u.renderIfBusy(w, r, nil, err, "login", "Sign in", func(m string) any { view.Error = m; return view }) {
		return
	}
	if err == nil {
		// StartSession re-checks the verified password inside its
		// transaction: a reset or disable that landed since Login wins.
		_, err = u.srv.StartSession(w, r, user, server.LoginInfo{Method: server.MethodPassword})
	}
	switch {
	case errors.Is(err, server.ErrBadCredentials):
		u.refuse(w, r, refusal{method: loginPassword, outcome: obs.LoginBadCredentials, status: http.StatusUnauthorized,
			msg: msgBadCredentials, auditAs: username}, view)
		return
	case errors.Is(err, server.ErrPasswordLoginDisabled):
		// Backstop only: checked above.
		view.Username = ""
		u.refuse(w, r, refusal{method: loginPassword, outcome: obs.LoginPasswordDisabled, status: http.StatusForbidden,
			msg: msgPasswordOff, auditAs: username}, view)
		return
	case err != nil:
		u.fail(w, r, nil, err)
		return
	}
	u.srv.Metrics().UILogin(loginPassword, obs.LoginOK)
	if user.MustChangePassword {
		next = "/ui/password?next=" + url.QueryEscape(next)
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

// handleLogout ends the session.
func (u *UI) handleLogout(w http.ResponseWriter, r *http.Request, _ *reqCtx) error {
	if err := u.srv.EndSession(w, r); err != nil {
		return err
	}
	u.redirect(w, r, "/ui/login")
	return nil
}

// handlePasswordForm shows the change-password page. A user without a
// password (single sign-on), or any user while password sign-in is off, is
// sent to the dashboard instead.
func (u *UI) handlePasswordForm(w http.ResponseWriter, r *http.Request, rc *reqCtx) error {
	if !u.passwordChangeable(rc.User) {
		u.redirect(w, r, "/ui/")
		return nil
	}
	u.render(w, r, rc, http.StatusOK, "password", "Change password",
		passwordView{Forced: rc.User.MustChangePassword, Next: safeNext(r.URL.Query().Get("next"))})
	return nil
}

// handlePassword changes the user's password. The current password is
// required even on a forced change, so a stolen session cannot take over
// the account; checking it is rate limited per client IP (shared with
// sign-in) and per user. Every session of the user ends; a fresh one is
// started. Refused (redirect to the dashboard, before any check or
// change) for a user without a password and while password sign-in is off.
func (u *UI) handlePassword(w http.ResponseWriter, r *http.Request, rc *reqCtx) error {
	if !u.passwordChangeable(rc.User) {
		u.redirect(w, r, "/ui/")
		return nil
	}
	view := passwordView{Forced: rc.User.MustChangePassword, Next: safeNext(r.PostFormValue("next"))}
	setErr := func(m string) any { view.Error = m; return view }
	current, pw := r.PostFormValue("current"), r.PostFormValue("password")
	verified := "" // the hash the current password was checked against
	switch {
	case len(pw) < minPasswordLen:
		view.Error = "The new password must be at least 12 characters."
	case pw != r.PostFormValue("confirm"):
		view.Error = "The new passwords do not match."
	case pw == current:
		view.Error = "The new password must differ from the current one."
	}
	if view.Error == "" {
		// Each check is a password guess: charge the caller's address
		// (shared with sign-in) and the user.
		if !u.logins.Allow(u.srv.ClientIP(r)) || !u.pwChecks.Allow("user:"+strconv.FormatInt(rc.User.ID, 10)) {
			u.logDenied(r, rc, "password check rate limited")
			view.Error = "Too many attempts. Wait a minute and try again."
			w.Header().Set("Retry-After", "60")
			u.render(w, r, rc, http.StatusTooManyRequests, "password", "Change password", view)
			return nil
		}
		checked, err := u.srv.Login(r.Context(), rc.User.Username, current)
		if err == nil {
			verified = checked.PasswordHash
		}
		switch {
		case u.renderIfBusy(w, r, rc, err, "password", "Change password", setErr):
			return nil
		case errors.Is(err, server.ErrBadCredentials):
			u.logDenied(r, rc, "wrong current password")
			view.Error = "The current password is incorrect."
		case err != nil:
			return err
		}
	}
	if view.Error != "" {
		u.render(w, r, rc, http.StatusBadRequest, "password", "Change password", view)
		return nil
	}
	// The change is made only if the checked hash is still current, so an
	// administrator's reset or disable since the check is not overwritten.
	err := u.srv.ChangePassword(r.Context(), rc.User, verified, pw)
	switch {
	case u.renderIfBusy(w, r, rc, err, "password", "Change password", setErr):
		return nil
	case errors.Is(err, server.ErrBadCredentials):
		u.logDenied(r, rc, "credentials changed during password change")
		view.Error = "Your password was changed or your account disabled meanwhile. Sign in again."
		u.render(w, r, rc, http.StatusBadRequest, "password", "Change password", view)
		return nil
	case err != nil:
		return err
	}
	if _, err := u.srv.StartSession(w, r, rc.User, server.LoginInfo{Method: server.MethodPassword}); err != nil {
		return err
	}
	http.Redirect(w, r, view.Next, http.StatusSeeOther)
	return nil
}

// safeNext returns next if it is a local UI path, else "/ui/". It is the
// only gate against open redirects. It refuses anything with a scheme or
// host (including protocol-relative "//host" and backslash tricks), any
// dot segment, literal or percent-encoded (a browser resolves "%2e%2e"
// too, so the path it follows could differ from the one checked), paths
// outside /ui/, the login and logout pages and the single sign-on
// endpoints.
func safeNext(next string) string {
	const home = "/ui/"
	if next == "" || !strings.HasPrefix(next, home) || strings.ContainsAny(next, "\\\r\n\t") {
		return home
	}
	pu, err := url.Parse(next)
	if err != nil || pu.Scheme != "" || pu.Host != "" || pu.User != nil || pu.Opaque != "" {
		return home
	}
	for _, seg := range strings.Split(pu.Path, "/") {
		if seg == "." || seg == ".." {
			return home
		}
	}
	clean := path.Clean(pu.Path)
	if !strings.HasPrefix(clean+"/", home) || strings.HasPrefix(clean, "//") {
		return home
	}
	if clean == "/ui/login" || clean == "/ui/logout" || strings.HasPrefix(clean+"/", oidcCookiePath+"/") {
		return home
	}
	return next
}

// localPath extracts the path and query of an absolute URL (htmx's
// HX-Current-URL); the result still goes through safeNext.
func localPath(raw string) string {
	pu, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return pu.RequestURI()
}
