package ui

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/deweysasser/whisper-network/internal/api"
	"github.com/deweysasser/whisper-network/internal/auth"
	"github.com/deweysasser/whisper-network/internal/auth/oidc/oidctest"
	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/obs/obstest"
	"github.com/deweysasser/whisper-network/internal/server"
	"github.com/deweysasser/whisper-network/internal/store"
)

// The user-facing copy of the single sign-on pages.
const (
	ssoExpired     = "That sign-in expired. Try again."
	ssoFailed      = "Sign-in failed. Try again."
	ssoNotAllowed  = "Your account is not allowed to use this service."
	ssoUnavailable = "Single sign-on is unavailable. Try again shortly."
	ssoCancelled   = "Sign-in was cancelled or refused by Acme ID."
	ssoButton      = "Sign in with Acme ID"
	pwTurnedOff    = "Password sign-in is turned off."
)

// samClaims are the ID-token claims of the usual test person.
func samClaims() map[string]any {
	return map[string]any{"preferred_username": "sam", "email": "sam@example.com", "email_verified": true,
		"name": "Sam Quinn"}
}

// ssoStartResp begins a sign-in and returns the raw response.
func (b *browser) ssoStartResp(next string) (*http.Response, string) {
	b.e.t.Helper()
	return b.get("/ui/oidc/start?next=" + url.QueryEscape(next))
}

// ssoStart begins a sign-in and returns the IdP authorization URL.
func (b *browser) ssoStart(next string) string {
	b.e.t.Helper()
	resp, body := b.ssoStartResp(next)
	require.Equal(b.e.t, http.StatusFound, resp.StatusCode, body)
	return resp.Header.Get("Location")
}

func (b *browser) ssoCallback(code, state string) (*http.Response, string) {
	b.e.t.Helper()
	return b.get("/ui/oidc/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state))
}

// sso runs a whole sign-in: start, consent at the IdP, callback.
func (b *browser) sso(idp *oidctest.Fake, next string) (*http.Response, string) {
	b.e.t.Helper()
	code, state := idp.Authorize(b.ssoStart(next))
	return b.ssoCallback(code, state)
}

func (b *browser) jar() *fakeJar { return b.c.Jar.(*fakeJar) }

// cookie returns the jar's value for name, or "".
func (b *browser) cookie(name string) string {
	j := b.jar()
	j.mu.Lock()
	defer j.mu.Unlock()
	if c, ok := j.c[name]; ok {
		return c.Value
	}
	return ""
}

func (b *browser) setCookie(name, value string) {
	b.jar().SetCookies(nil, []*http.Cookie{{Name: name, Value: value}})
}

func respCookie(resp *http.Response, name string) *http.Cookie {
	for _, c := range resp.Cookies() {
		if c.Name == name {
			return c
		}
	}
	return nil
}

// metricsText is the server's Prometheus exposition.
func (e *env) metricsText() string {
	var b bytes.Buffer
	e.srv.Metrics().WritePrometheus(&b)
	return b.String()
}

func loginsMetric(method, outcome string, n int) string {
	return fmt.Sprintf("whisper_ui_logins_total{method=%q,outcome=%q} %d\n", method, outcome, n)
}

// loginFailures returns the target and decoded details of each
// auth.login_failed entry, oldest first.
func (e *env) loginFailures() []map[string]any {
	e.t.Helper()
	es := e.auditActions("auth.login_failed")
	var out []map[string]any
	for i := len(es) - 1; i >= 0; i-- {
		d := map[string]any{}
		require.NoError(e.t, json.Unmarshal([]byte(es[i].Detail), &d))
		d["target"] = es[i].Target
		out = append(out, d)
	}
	return out
}

// lastDenied returns the newest auth.denied log line.
func (e *env) lastDenied() map[string]any {
	e.t.Helper()
	ds := e.logs.events(e.t, obs.EventAuthDenied)
	require.NotEmpty(e.t, ds)
	return ds[len(ds)-1]
}

// unaudited is assertRefusal's target for a refusal that writes no audit
// entry (anyone can trigger it without a limiter in front).
const unaudited = "-"

// assertRefusal checks the observability of a refused OIDC sign-in: the
// metric (counted n times), the auth.denied log and the audit entry (none
// at all with that reason when target is unaudited).
func assertRefusal(t *testing.T, e *env, outcome string, n int, target string) {
	t.Helper()
	assert.Contains(t, e.metricsText(), loginsMetric("oidc", outcome, n))
	d := e.lastDenied()
	assert.Equal(t, "oidc", d[obs.FieldMethod])
	assert.Equal(t, outcome, d[obs.FieldReason])
	assert.NotEmpty(t, d[obs.FieldRemote])
	fs := e.loginFailures()
	if target == unaudited {
		for _, f := range fs {
			assert.NotEqual(t, outcome, f["reason"], "no audit entry for %s", outcome)
		}
		return
	}
	require.NotEmpty(t, fs)
	assert.Equal(t, outcome, fs[len(fs)-1]["reason"])
	assert.Equal(t, target, fs[len(fs)-1]["target"])
}

func TestOIDCFullFlow(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())
	b := e.browser()

	resp, body := b.ssoStartResp("/ui/queues")
	require.Equal(t, http.StatusFound, resp.StatusCode, body)
	c := respCookie(resp, oidcCookieName)
	require.NotNil(t, c)
	assert.Equal(t, "/ui/oidc", c.Path)
	assert.True(t, c.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)
	assert.Equal(t, 600, c.MaxAge)
	assert.False(t, c.Secure, "CookieSecure is off")

	code, state := idp.Authorize(resp.Header.Get("Location"))
	resp, body = b.ssoCallback(code, state)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	assert.Equal(t, "/ui/queues", resp.Header.Get("Location"))
	cleared := respCookie(resp, oidcCookieName)
	require.NotNil(t, cleared, "the callback clears wn_oidc")
	assert.Equal(t, "/ui/oidc", cleared.Path)
	assert.Negative(t, cleared.MaxAge)
	assert.NotNil(t, respCookie(resp, server.SessionCookieName))

	resp, body = b.get("/ui/")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Contains(t, body, "sam")
	assert.Contains(t, e.metricsText(), loginsMetric("oidc", "ok", 1))

	acts, _ := e.auditSince(0)
	create, login := -1, -1
	for i, a := range acts {
		switch a {
		case "user.create user:sam user:sam":
			create = i
		case "auth.login user:sam user:sam":
			login = i
		}
	}
	require.NotEqual(t, -1, create, acts)
	require.NotEqual(t, -1, login, acts)
	assert.Less(t, create, login, "user.create, then auth.login")
	logins := e.auditActions("auth.login")
	require.NotEmpty(t, logins)
	assert.Contains(t, logins[0].Detail, `"method":"oidc"`)
	ev := e.logs.events(t, obs.EventAuthLogin)
	require.NotEmpty(t, ev)
	assert.Equal(t, "oidc", ev[len(ev)-1][obs.FieldMethod])
	assert.Equal(t, true, ev[len(ev)-1][obs.FieldNewUser])

	// A second sign-in finds the same account.
	resp, _ = e.browser().sso(idp, "")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/ui/", resp.Header.Get("Location"))
	assert.Contains(t, e.metricsText(), loginsMetric("oidc", "ok", 2))
	n := 0
	for _, a := range e.auditActions("user.create") {
		if a.Target == "user:sam" {
			n++
		}
	}
	assert.Equal(t, 1, n, "one account")
}

// TestOIDCCookieSecure: with Secure cookies the attempt cookie takes the
// __Host- prefix, which requires Path=/; the flow still completes.
func TestOIDCCookieSecure(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t, func(c *server.Config) { c.CookieSecure = true })
	idp.SetClaims(samClaims())
	b := e.browser()
	resp, _ := b.ssoStartResp("/ui/queues")
	assert.Nil(t, respCookie(resp, "wn_oidc"))
	c := respCookie(resp, "__Host-wn_oidc")
	require.NotNil(t, c)
	assert.True(t, c.Secure)
	assert.Equal(t, "/", c.Path)
	assert.Empty(t, c.Domain)
	assert.True(t, c.HttpOnly)
	assert.Equal(t, http.SameSiteLaxMode, c.SameSite)

	code, state := idp.Authorize(resp.Header.Get("Location"))
	resp, body := b.ssoCallback(code, state)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	assert.Equal(t, "/ui/queues", resp.Header.Get("Location"))
	cleared := respCookie(resp, "__Host-wn_oidc")
	require.NotNil(t, cleared)
	assert.Equal(t, "/", cleared.Path)
	assert.Negative(t, cleared.MaxAge)
}

func TestOIDCFlowLeaksNoSecrets(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())
	b := e.browser()
	authURL := b.ssoStart("")
	cookie := b.cookie(oidcCookieName)
	require.NotEmpty(t, cookie)
	// Read the stored attempt (and put it back) to learn the nonce and
	// PKCE verifier.
	row, err := e.st.TakeOIDCLogin(e.ctx, auth.HashToken(cookie))
	require.NoError(t, err)
	require.NoError(t, e.st.CreateOIDCLogin(e.ctx, *row))
	code, state := idp.Authorize(authURL)
	resp, body := b.ssoCallback(code, state)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
	idToken, access := idp.LastTokens()
	require.NotEmpty(t, idToken)

	// A refused sign-in too: its denial must not leak claim values either.
	b2 := e.browser()
	code2, state2 := idp.Authorize(b2.ssoStart(""))
	resp, _ = b2.ssoCallback(code2, state2+"x")
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)

	logs := e.logs.Bytes()
	obstest.AssertClean(t, logs)
	var audit strings.Builder
	for _, a := range e.auditActions("") {
		audit.WriteString(a.Actor + " " + a.Target + " " + a.Detail + "\n")
	}
	for what, secret := range map[string]string{"code": code, "state": state, "nonce": row.Nonce,
		"verifier": row.Verifier, "cookie": cookie, "id token": idToken, "access token": access,
		"client secret": testClientSecret, "subject": oidctest.DefaultSubject, "email": "sam@example.com",
		"display name": "Sam Quinn", "code 2": code2, "state 2": state2} {
		assert.NotContains(t, string(logs), secret, "log leaks the %s", what)
		assert.NotContains(t, audit.String(), secret, "audit leaks the %s", what)
	}
}

func TestOIDCCallbackReplay(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())
	b := e.browser()
	code, state := idp.Authorize(b.ssoStart(""))
	cookie := b.cookie(oidcCookieName)
	resp, _ := b.ssoCallback(code, state)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	b.setCookie(oidcCookieName, cookie)
	resp, body := b.ssoCallback(code, state)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, ssoExpired)
	assert.Contains(t, body, ssoButton, "the page offers another try")
	assertRefusal(t, e, "oidc_state", 1, unaudited)
}

// TestOIDCCallbackStaleTab: two sign-ins started in one browser; the
// first one's callback finds the second's cookie.
func TestOIDCCallbackStaleTab(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())
	b := e.browser()
	first := b.ssoStart("")
	_ = b.ssoStart("")
	code, state := idp.Authorize(first)
	resp, body := b.ssoCallback(code, state)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, ssoExpired)
	assertRefusal(t, e, "oidc_state", 1, unaudited)
}

func TestOIDCCallbackStateRefusals(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())
	cases := map[string]func(b *browser) (*http.Response, string){
		"no cookie": func(b *browser) (*http.Response, string) {
			code, state := idp.Authorize(b.ssoStart(""))
			b.jar().SetCookies(nil, []*http.Cookie{{Name: oidcCookieName, MaxAge: -1}})
			return b.ssoCallback(code, state)
		},
		"unknown cookie": func(b *browser) (*http.Response, string) {
			code, state := idp.Authorize(b.ssoStart(""))
			b.setCookie(oidcCookieName, "not-a-real-attempt")
			return b.ssoCallback(code, state)
		},
		"expired": func(b *browser) (*http.Response, string) {
			code, state := idp.Authorize(b.ssoStart(""))
			e.clk.Advance(10*time.Minute + time.Second)
			return b.ssoCallback(code, state)
		},
		"wrong state": func(b *browser) (*http.Response, string) {
			code, _ := idp.Authorize(b.ssoStart(""))
			return b.ssoCallback(code, "forged-state")
		},
		"no state": func(b *browser) (*http.Response, string) {
			code, _ := idp.Authorize(b.ssoStart(""))
			return b.get("/ui/oidc/callback?code=" + url.QueryEscape(code))
		},
	}
	n := 0
	for name, run := range cases {
		n++
		b := e.browser()
		resp, body := run(b)
		assert.Equal(t, http.StatusBadRequest, resp.StatusCode, name)
		assert.Contains(t, body, ssoExpired, name)
		assertRefusal(t, e, "oidc_state", n, unaudited)
		c := respCookie(resp, oidcCookieName)
		require.NotNil(t, c, name)
		assert.Negative(t, c.MaxAge, name)
	}
	_, err := e.st.UserByUsername(e.ctx, "sam")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

func TestOIDCCallbackIdPError(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	b := e.browser()
	_, state := idp.Authorize(b.ssoStart(""))
	resp, body := b.get("/ui/oidc/callback?error=access_denied&error_description=" +
		url.QueryEscape("the user said no") + "&state=" + url.QueryEscape(state))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, ssoCancelled)
	assertRefusal(t, e, "oidc_idp_error", 1, "")
	ev := e.logs.events(t, obs.EventOIDCIdPError)
	require.NotEmpty(t, ev)
	assert.Equal(t, "authorize", ev[len(ev)-1][obs.FieldOp])
	assert.Equal(t, "access_denied: the user said no", ev[len(ev)-1][obs.FieldError])
	c := respCookie(resp, oidcCookieName)
	require.NotNil(t, c)
	assert.Negative(t, c.MaxAge)

	// The attempt was used up: the code cannot be redeemed afterwards.
	code, state := idp.Authorize(b.ssoStart(""))
	cookie := b.cookie(oidcCookieName)
	resp, _ = b.get("/ui/oidc/callback?error=login_required&state=" + url.QueryEscape(state))
	require.Equal(t, http.StatusBadRequest, resp.StatusCode)
	b.setCookie(oidcCookieName, cookie)
	resp, _ = b.ssoCallback(code, state)
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assertRefusal(t, e, "oidc_state", 1, unaudited)
}

func TestOIDCExchangeFailures(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())

	idp.SetAudience("someone-else")
	resp, body := e.browser().sso(idp, "")
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, ssoFailed)
	assertRefusal(t, e, "oidc_token", 1, "")
	assert.NotEmpty(t, e.lastDenied()[obs.FieldError], "the loggable failure text")
	idp.SetAudience("")

	idp.FailUserinfo(http.StatusInternalServerError)
	resp, body = e.browser().sso(idp, "")
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Contains(t, body, ssoFailed)
	assertRefusal(t, e, "oidc_exchange", 1, "")
	idp.FailUserinfo(0)

	// The token endpoint failing is an IdP failure too: 502, audited.
	idp.FailToken(http.StatusInternalServerError)
	b := e.browser()
	code, state := idp.Authorize(b.ssoStart(""))
	resp, body = b.ssoCallback(code, state)
	assert.Equal(t, http.StatusBadGateway, resp.StatusCode)
	assert.Contains(t, body, ssoFailed)
	assertRefusal(t, e, "oidc_exchange", 2, "")
	assert.Equal(t, "exchange", e.lastDenied()[obs.FieldOp])
	idp.FailToken(0)

	_, err := e.st.UserByUsername(e.ctx, "sam")
	assert.ErrorIs(t, err, store.ErrNotFound)

	logs := string(e.logs.Bytes())
	obstest.AssertClean(t, []byte(logs))
	idToken, access := idp.LastTokens()
	for what, secret := range map[string]string{"code": code, "state": state, "id token": idToken,
		"access token": access, "email": "sam@example.com", "display name": "Sam Quinn",
		"client secret": testClientSecret, "subject": oidctest.DefaultSubject, "audience": "someone-else"} {
		if secret != "" {
			assert.NotContains(t, logs, secret, "log leaks the %s", what)
		}
	}
}

func TestOIDCRequiredClaim(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t, func(c *server.Config) {
		c.OIDCAllowAnyUser = false
		c.OIDCRequire = []auth.ClaimRequirement{{Name: "groups", Value: "whisper-users"}}
	})
	claims := samClaims()
	claims["groups"] = []any{"staff", "other-team"}
	idp.SetClaims(claims)
	resp, body := e.browser().sso(idp, "")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Contains(t, body, ssoNotAllowed)
	_, err := e.st.UserByUsername(e.ctx, "sam")
	assert.ErrorIs(t, err, store.ErrNotFound, "no account for a refused person")
	assertRefusal(t, e, "oidc_claim", 1, "")
	assert.Equal(t, "groups", e.lastDenied()[obs.FieldClaim], "the claim's name only")
	assert.NotContains(t, string(e.logs.Bytes()), "other-team", "never a claim value")

	claims["groups"] = []any{"staff", "whisper-users"}
	idp.SetClaims(claims)
	resp, _ = e.browser().sso(idp, "")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	// Checked on every sign-in: removed from the group, refused again,
	// and the refusal names the (now linked) user.
	claims["groups"] = []any{"staff"}
	idp.SetClaims(claims)
	resp, body = e.browser().sso(idp, "")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Contains(t, body, ssoNotAllowed)
	assertRefusal(t, e, "oidc_claim", 2, "user:sam")
	assert.Equal(t, "sam", e.lastDenied()[obs.FieldUser])
}

func TestOIDCDisabledUser(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())
	resp, _ := e.browser().sso(idp, "")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	require.NoError(t, e.srv.Ops().DisableUser(e.ctx, server.CLIActor(), "sam"))

	resp, body := e.browser().sso(idp, "")
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Contains(t, body, ssoNotAllowed)
	assertRefusal(t, e, "disabled", 1, "user:sam")
	u, err := e.st.UserByUsername(e.ctx, "sam")
	require.NoError(t, err)
	assert.NotNil(t, u.DisabledAt, "the IdP never revives a disabled user")
}

func TestOIDCUnavailable(t *testing.T) {
	t.Parallel()
	idp := oidctest.New(t)
	idp.FailDiscovery(true)
	e := newEnv(t, withOIDC(idp))
	e.start()
	b := e.browser()
	resp, body := b.ssoStartResp("")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Contains(t, body, ssoUnavailable)
	assert.Equal(t, "5", resp.Header.Get("Retry-After"))
	assert.Nil(t, respCookie(resp, oidcCookieName))
	assertRefusal(t, e, "oidc_unavailable", 1, "")
	_, body = b.get("/ui/login")
	assert.Contains(t, body, ssoButton, "the button renders while the IdP is down")

	// A callback for an attempt made before the IdP went away (planted
	// here: start refuses while it is down) is refused the same way.
	require.NoError(t, e.st.CreateOIDCLogin(e.ctx, store.OIDCLogin{ID: auth.HashToken("planted-cookie"),
		State: "planted-state", Nonce: "n", Verifier: "v", Next: "/ui/", ExpiresAt: e.clk.Now().Add(time.Minute)}))
	b.setCookie(oidcCookieName, "planted-cookie")
	resp, body = b.ssoCallback("some-code", "planted-state")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "5", resp.Header.Get("Retry-After"))
	assert.Contains(t, body, ssoUnavailable)
	assertRefusal(t, e, "oidc_unavailable", 2, "")
}

// TestOIDCCallbackNoCode: a valid attempt redirected back with neither a
// code nor an error is refused as oidc_token without calling the IdP.
func TestOIDCCallbackNoCode(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	b := e.browser()
	_, state := idp.Authorize(b.ssoStart(""))
	resp, body := b.get("/ui/oidc/callback?state=" + url.QueryEscape(state))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, ssoFailed)
	assertRefusal(t, e, "oidc_token", 1, "")
	assert.NotContains(t, e.metricsText(), `whisper_oidc_idp_seconds_count{op="exchange"}`, "the IdP is not called")
}

func TestOIDCStartRateLimited(t *testing.T) {
	t.Parallel()
	e, _ := newOIDCEnv(t)
	b := e.browser()
	for range loginBurst {
		_ = b.ssoStart("")
	}
	resp, body := b.ssoStartResp("")
	assert.Equal(t, http.StatusTooManyRequests, resp.StatusCode)
	assert.Contains(t, body, "Too many sign-in attempts")
	assert.Contains(t, e.metricsText(), loginsMetric("oidc", "rate_limited", 1))
	assert.Equal(t, "60", resp.Header.Get("Retry-After"))
	assertRefusal(t, e, "rate_limited", 1, unaudited)
}

func TestOIDCNextIsSafe(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())
	for _, next := range []string{"https://evil.example/", "//evil.example/ui/", "/ui/oidc/start", "/ui/oidc/callback?code=x"} {
		resp, body := e.browser().sso(idp, next)
		require.Equal(t, http.StatusSeeOther, resp.StatusCode, body)
		assert.Equal(t, "/ui/", resp.Header.Get("Location"), next)
	}
	// A next on the callback itself is ignored.
	b := e.browser()
	code, state := idp.Authorize(b.ssoStart("/ui/queues"))
	resp, _ := b.get("/ui/oidc/callback?code=" + url.QueryEscape(code) + "&state=" + url.QueryEscape(state) +
		"&next=" + url.QueryEscape("https://evil.example/"))
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/ui/queues", resp.Header.Get("Location"))
}

// TestOIDCUsernameExhausted: no free username is a server error, not a
// refusal outcome.
func TestOIDCUsernameExhausted(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	e.user("sam")
	for n := 2; n <= 20; n++ {
		e.user(fmt.Sprintf("sam-%d", n))
	}
	idp.SetClaims(samClaims())
	resp, body := e.browser().sso(idp, "")
	assert.Equal(t, http.StatusInternalServerError, resp.StatusCode)
	assert.Contains(t, body, "Something went wrong.")
	assert.NotContains(t, e.metricsText(), `whisper_ui_logins_total{method="oidc"`, "no outcome for a server error")
	var found bool
	for _, line := range bytes.Split(e.logs.Bytes(), []byte("\n")) {
		if bytes.Contains(line, []byte(`"username_exhausted"`)) && bytes.Contains(line, []byte(`"level":"error"`)) {
			found = true
		}
	}
	assert.True(t, found, "logged at error level with reason username_exhausted")
}

func TestOIDCLoginPage(t *testing.T) {
	t.Parallel()
	e, _ := newOIDCEnv(t)
	resp, body := e.browser().get("/ui/login?next=" + url.QueryEscape("/ui/queues?x=1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assertSecurityHeaders(t, resp, "login with SSO")
	assert.Contains(t, body, ssoButton)
	assert.Contains(t, body, `href="/ui/oidc/start?next=%2fui%2fqueues%3fx%3d1"`)
	assert.Less(t, strings.Index(body, ssoButton), strings.Index(body, `name="password"`), "button above the form")
	assert.NotContains(t, body, "<style")
	assert.NotContains(t, body, "style=")
	assert.NotContains(t, body, "hx-on")

	// Without OIDC there is no button.
	_, body = newEnv(t).browser().get("/ui/login")
	assert.NotContains(t, body, "/ui/oidc/start")
	assert.Contains(t, body, `name="password"`)
	resp, _ = newEnv(t).browser().get("/ui/oidc/start")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp, _ = newEnv(t).browser().get("/ui/oidc/callback?code=x&state=y")
	assert.Equal(t, http.StatusNotFound, resp.StatusCode, "no callback without OIDC")
	assert.Nil(t, respCookie(resp, oidcCookieName))
}

func TestPasswordLoginDisabled(t *testing.T) {
	t.Parallel()
	e, _ := newOIDCEnv(t, func(c *server.Config) { c.DisablePasswordLogin = true })
	e.user("alice")
	b := e.browser()
	right, rightBody := b.submitLogin("alice", "alice-password", "")
	wrong, wrongBody := b.submitLogin("alice", "not-alices-password", "")
	assert.Equal(t, http.StatusForbidden, right.StatusCode)
	assert.Equal(t, right.StatusCode, wrong.StatusCode)
	assert.Equal(t, rightBody, wrongBody, "no password oracle")
	assert.Contains(t, rightBody, pwTurnedOff)
	assert.Nil(t, respCookie(right, server.SessionCookieName))

	// Checked before the rate limiter: never 429, never a password check.
	for range loginBurst + 2 {
		resp, _ := b.submitLogin("alice", "alice-password", "")
		require.Equal(t, http.StatusForbidden, resp.StatusCode)
	}
	fs := e.loginFailures()
	require.NotEmpty(t, fs)
	assert.Equal(t, "password_login_disabled", fs[len(fs)-1]["reason"])
	assert.Contains(t, e.metricsText(), loginsMetric("password", "password_login_disabled", loginBurst+4))
	d := e.lastDenied()
	assert.Equal(t, "password", d[obs.FieldMethod])
	assert.Equal(t, "password_login_disabled", d[obs.FieldReason])

	_, body := b.get("/ui/login")
	assert.NotContains(t, body, `name="password"`)
	assert.NotContains(t, body, `action="/ui/login"`)
	assert.Contains(t, body, ssoButton)
}

// sessionFor gives b a session for the user name created directly through
// Ops, as if it predated --disable-password-login.
func (b *browser) sessionFor(name string) {
	e := b.e
	e.t.Helper()
	u, err := e.st.UserByUsername(e.ctx, name)
	require.NoError(e.t, err)
	cookie, err := auth.NewSessionID()
	require.NoError(e.t, err)
	csrf, err := auth.NewCSRFToken()
	require.NoError(e.t, err)
	require.NoError(e.t, e.srv.Ops().CreateSession(e.ctx, u, store.Session{ID: auth.HashToken(cookie), UserID: u.ID,
		CSRF: csrf, ExpiresAt: e.clk.Now().Add(time.Hour)}, "", "127.0.0.1", server.MethodPassword))
	b.setCookie(server.SessionCookieName, cookie)
	b.csrf = csrf
}

func TestSSOUserNoPasswordPage(t *testing.T) {
	t.Parallel()
	t.Run("sso user", func(t *testing.T) {
		e, idp := newOIDCEnv(t)
		idp.SetClaims(samClaims())
		b := e.browser()
		resp, _ := b.sso(idp, "")
		require.Equal(t, http.StatusSeeOther, resp.StatusCode)
		b.refreshCSRF()
		resp, _ = b.get("/ui/password")
		assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, "/ui/", resp.Header.Get("Location"))
		resp, _ = b.post("/ui/password", changeForm("anything-at-all", "a-brand-new-password"))
		assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, "/ui/", resp.Header.Get("Location"))
		u, err := e.st.UserByUsername(e.ctx, "sam")
		require.NoError(t, err)
		assert.Empty(t, u.PasswordHash, "still no password")
		resp, _ = b.get("/ui/")
		assert.Equal(t, http.StatusOK, resp.StatusCode, "still signed in")
	})
	t.Run("password login disabled", func(t *testing.T) {
		e, _ := newOIDCEnv(t, func(c *server.Config) { c.DisablePasswordLogin = true })
		created, err := e.srv.Ops().CreateUser(e.ctx, server.CLIActor(), api.CreateUserRequest{Username: "pat"})
		require.NoError(t, err)
		require.True(t, created.MustChangePassword)
		b := e.browser()
		b.sessionFor("pat")
		resp, _ := b.get("/ui/")
		assert.Equal(t, http.StatusOK, resp.StatusCode, "no forced change that could never be made")
		resp, _ = b.get("/ui/password")
		assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, "/ui/", resp.Header.Get("Location"))
		resp, _ = b.post("/ui/password", changeForm(created.Password, "a-brand-new-password"))
		assert.Equal(t, http.StatusSeeOther, resp.StatusCode)
		assert.Equal(t, "/ui/", resp.Header.Get("Location"))
		_, err = e.srv.Login(e.ctx, "pat", created.Password)
		assert.NoError(t, err, "password unchanged")
		resp, _ = b.get("/ui/")
		assert.Equal(t, http.StatusOK, resp.StatusCode, "not signed out")
	})
}

func TestEnableUserUI(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user("root", api.Grant{Role: api.RoleAdmin, Scope: "*"})
	e.user("bob")
	e.user("dora")
	require.NoError(t, e.srv.Ops().DisableUser(e.ctx, server.CLIActor(), "dora"))

	bob := e.login("bob")
	resp, _ := bob.post("/ui/users/dora/enable", nil)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)

	root := e.login("root")
	_, body := root.get("/ui/users")
	assert.Contains(t, body, `action="/ui/users/dora/enable"`)
	assert.Contains(t, body, `hx-confirm="Enable dora?"`)
	assert.NotContains(t, body, `action="/ui/users/bob/enable"`, "only disabled users")
	resp, _ = root.post("/ui/users/dora/enable", nil)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/ui/users", resp.Header.Get("Location"))
	es := e.auditActions("user.enable")
	require.Len(t, es, 1)
	assert.Equal(t, "user:dora", es[0].Target)
	assert.Equal(t, "user:root", es[0].Actor)
	resp, _ = e.browser().submitLogin("dora", "dora-password", "")
	assert.Equal(t, http.StatusSeeOther, resp.StatusCode, "dora can sign in again")

	resp, _ = root.post("/ui/users/nobody/enable", nil)
	assert.Equal(t, http.StatusNotFound, resp.StatusCode)
	resp, _ = root.do("POST", "/ui/users/dora/enable", url.Values{}, nil)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode, "CSRF required")
}

func TestUsersPageShowsSignInMethod(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	e.user("root", api.Grant{Role: api.RoleAdmin, Scope: "*"})
	idp.SetClaims(samClaims())
	resp, _ := e.browser().sso(idp, "")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	idp.SetClaims(map[string]any{"sub": "subject-2", "preferred_username": "pat", "email": "pat@example.com",
		"email_verified": false, "name": "Pat Doe"})
	resp, _ = e.browser().sso(idp, "")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)

	_, body := e.login("root").get("/ui/users")
	row := func(name string) string {
		i := strings.Index(body, "<td>"+name+"</td>")
		require.GreaterOrEqual(t, i, 0, name)
		j := strings.Index(body[i:], "</tr>")
		return body[i : i+j]
	}
	sam := row("sam")
	assert.Contains(t, sam, "SSO")
	assert.Contains(t, sam, "sam@example.com")
	assert.Contains(t, sam, "Sam Quinn")
	assert.Contains(t, sam, "last sign-in")
	assert.Contains(t, sam, "Sam Quinn (name from IdP)")
	assert.Contains(t, sam, "<strong>sam@example.com</strong>", "the verified email is prominent")
	assert.Contains(t, sam, `hx-confirm="Grant this role to sam? They sign in with SSO (`+idp.URL()+`) as sam@example.com."`)
	pat := row("pat")
	assert.Contains(t, pat, "SSO")
	assert.NotContains(t, pat, "pat@example.com", "only a verified email")
	assert.Contains(t, pat, "Pat Doe (name from IdP)")
	assert.Contains(t, pat, "(no verified email)")
	assert.Contains(t, pat, `hx-confirm="Grant this role to pat? They sign in with SSO (`+idp.URL()+`) with no verified email."`)
	assert.NotContains(t, row("root"), "hx-confirm=\"Grant", "no confirmation for password users")
	assert.Contains(t, row("root"), "password")
	assert.NotContains(t, row("root"), "SSO")
	assert.Contains(t, body, "Sign-in")
}

func TestPasswordLoginMetrics(t *testing.T) {
	t.Parallel()
	e := newEnv(t)
	e.user("alice")
	b := e.browser()
	resp, _ := b.submitLogin("alice", "alice-password", "")
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	resp, _ = b.submitLogin("alice", "wrong-password!", "")
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	d := e.lastDenied()
	assert.Equal(t, "password", d[obs.FieldMethod])
	assert.Equal(t, "bad_credentials", d[obs.FieldReason])
	for range loginBurst {
		_, _ = b.submitLogin("alice", "wrong-password!", "")
	}
	m := e.metricsText()
	assert.Contains(t, m, loginsMetric("password", "ok", 1))
	assert.Contains(t, m, loginsMetric("password", "bad_credentials", loginBurst-1))
	assert.Contains(t, m, loginsMetric("password", "rate_limited", 2))
	assert.Equal(t, "rate_limited", e.lastDenied()[obs.FieldReason])
}

// TestOIDCCallbackDirect drives the handler without a browser to pin the
// cookie clearing on a request with no query at all.
func TestOIDCCallbackDirect(t *testing.T) {
	t.Parallel()
	e, _ := newOIDCEnv(t)
	rec := httptest.NewRecorder()
	e.srv.Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/ui/oidc/callback", nil))
	assert.Equal(t, http.StatusBadRequest, rec.Code)
	assert.Contains(t, rec.Header().Get("Set-Cookie"), oidcCookieName+"=;")
	assert.Contains(t, rec.Header().Get("Set-Cookie"), "Path=/ui/oidc")
}

// TestOIDCForgedIdPError: an ?error= redirect without the attempt's cookie
// is a state refusal, unaudited, and leaves the real attempt usable.
func TestOIDCForgedIdPError(t *testing.T) {
	t.Parallel()
	e, idp := newOIDCEnv(t)
	idp.SetClaims(samClaims())
	victim := e.browser()
	code, state := idp.Authorize(victim.ssoStart("/ui/queues"))

	resp, body := e.browser().get("/ui/oidc/callback?error=access_denied&state=" + url.QueryEscape(state))
	assert.Equal(t, http.StatusBadRequest, resp.StatusCode)
	assert.Contains(t, body, ssoExpired)
	assert.NotContains(t, body, ssoCancelled)
	assertRefusal(t, e, "oidc_state", 1, unaudited)
	assert.Empty(t, e.logs.events(t, obs.EventOIDCIdPError), "not the IdP's error")
	assert.NotContains(t, e.metricsText(), `whisper_ui_logins_total{method="oidc",outcome="oidc_idp_error"}`)

	resp, _ = victim.ssoCallback(code, state)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "/ui/queues", resp.Header.Get("Location"))
}

// TestSignInRefusalAuditBounded: refusals anyone can send without a
// limiter in front write a bounded number of audit rows.
func TestSignInRefusalAuditBounded(t *testing.T) {
	t.Parallel()
	t.Run("cookieless callbacks", func(t *testing.T) {
		e, _ := newOIDCEnv(t)
		b := e.browser()
		for range loginBurst + 1 {
			resp, _ := b.get("/ui/oidc/callback?code=x&state=y")
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
			resp, _ = b.get("/ui/oidc/callback?error=access_denied&state=y")
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		}
		assert.Empty(t, e.loginFailures())
		assert.Contains(t, e.metricsText(), loginsMetric("oidc", "oidc_state", 2*(loginBurst+1)))
		assert.Len(t, e.logs.events(t, obs.EventAuthDenied), 2*(loginBurst+1))
	})
	t.Run("password sign-in off", func(t *testing.T) {
		e, _ := newOIDCEnv(t, func(c *server.Config) { c.DisablePasswordLogin = true })
		e.user("alice")
		b := e.browser()
		_, first := b.submitLogin("alice", "alice-password", "")
		for i := range loginBurst + 3 {
			pw := "alice-password"
			if i%2 == 1 {
				pw = "wrong-password!!"
			}
			resp, body := b.submitLogin("alice", pw, "")
			require.Equal(t, http.StatusForbidden, resp.StatusCode)
			require.Equal(t, first, body, "every response identical")
		}
		fs := e.loginFailures()
		assert.Len(t, fs, loginBurst, "audit rows bounded by the limiter's burst")
		assert.Contains(t, e.metricsText(), loginsMetric("password", "password_login_disabled", loginBurst+4))
	})
}
