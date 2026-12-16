package server

import (
	"errors"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/deweysasser/whisper-network/internal/api"
	"github.com/deweysasser/whisper-network/internal/auth"
	"github.com/deweysasser/whisper-network/internal/auth/oidc/oidctest"
	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/obs/obstest"
	"github.com/deweysasser/whisper-network/internal/store"
)

func TestConfigValidateOIDC(t *testing.T) {
	t.Parallel()
	base := func() Config {
		c := DefaultConfig()
		c.DataDir = t.TempDir()
		return c
	}
	req := []auth.ClaimRequirement{{Name: "groups", Value: "wn"}}
	for _, tc := range []struct {
		name    string
		mod     func(*Config)
		wantErr []string // substrings; nil means valid
	}{
		{"no oidc", func(*Config) {}, nil},
		{"issuer without public url", func(c *Config) {
			c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://idp.example", "wn", req
		}, []string{"public"}},
		{"issuer without client id", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCRequire = "https://wn.example", "https://idp.example", req
		}, []string{"client"}},
		{"issuer with neither require nor allow-any", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID = "https://wn.example", "https://idp.example", "wn"
		}, []string{"--oidc-require", "--oidc-allow-any-user"}},
		{"disable password login without issuer", func(c *Config) {
			c.DisablePasswordLogin = true
		}, []string{"--disable-password-login"}},
		{"issuer with require", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://wn.example", "https://idp.example", "wn", req
		}, nil},
		{"issuer not a URL", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://wn.example", "idp.example", "wn", req
		}, []string{"--oidc-issuer", "https"}},
		{"issuer over http", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://wn.example", "http://idp.example", "wn", req
		}, []string{"--oidc-issuer", "https"}},
		{"issuer with another scheme", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://wn.example", "ftp://idp.example", "wn", req
		}, []string{"--oidc-issuer"}},
		{"issuer without host", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://wn.example", "https:///realms/x", "wn", req
		}, []string{"--oidc-issuer"}},
		{"issuer over http on loopback", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://wn.example", "http://127.0.0.1:5556/dex", "wn", req
		}, nil},
		{"issuer over http on localhost", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://wn.example", "http://localhost:8080", "wn", req
		}, nil},
		{"issuer over http on ::1", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCRequire = "https://wn.example", "http://[::1]:8080", "wn", req
		}, nil},
		{"issuer with allow-any, password login off", func(c *Config) {
			c.PublicURL, c.OIDCIssuer, c.OIDCClientID = "https://wn.example", "https://idp.example", "wn"
			c.OIDCAllowAnyUser, c.DisablePasswordLogin = true, true
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.mod(&c)
			c.applyDefaults()
			err := c.Validate()
			if tc.wantErr == nil {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			for _, s := range tc.wantErr {
				assert.Contains(t, err.Error(), s)
			}
		})
	}
}

// ssoUser creates a passwordless, identity-linked user directly in the store.
func ssoUser(t *testing.T, h *harness, name string) *store.User {
	t.Helper()
	var u *store.User
	require.NoError(t, h.st.InTx(h.ctx, func(tx *store.Tx) error {
		var err error
		u, err = tx.CreateSSOUser(h.ctx, name, store.Identity{Issuer: "https://idp.example", Subject: "sub-" + name})
		return err
	}))
	return u
}

func TestLoginRefusesEmptyHash(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ssoUser(t, h, "sam")
	// auth.VerifyPassword also rejects an empty hash, so this documents the
	// behaviour rather than proving Login's explicit empty-hash branch
	// (which exists for defence in depth and equal timing).
	for _, pw := range []string{"", "anything"} {
		u, err := h.srv.Login(h.ctx, "sam", pw)
		assert.ErrorIs(t, err, ErrBadCredentials, "password %q", pw)
		assert.Nil(t, u)
	}
}

func TestResetPasswordRefusesSSOUser(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ssoUser(t, h, "sam")
	mark := h.auditMark()
	_, err := h.srv.Ops().ResetPassword(h.ctx, CLIActor(), "sam", "a-new-password-123")
	require.Error(t, err)
	assert.True(t, errors.Is(err, store.ErrConflict), "%v", err)
	assert.Contains(t, err.Error(), "user signs in with SSO")
	status, _ := ErrorStatus(err)
	assert.Equal(t, 409, status)
	assert.Equal(t, mark, h.auditMark(), "no audit entry")
	u, err := h.st.UserByUsername(h.ctx, "sam")
	require.NoError(t, err)
	assert.Empty(t, u.PasswordHash, "still passwordless")
}

// newServerOn builds a second server on h's store and blobs with cfg
// adjusted by mod, logging to its own buffer.
func newServerOn(t *testing.T, h *harness, mod func(*Config)) (*Server, *syncBuffer, *obs.Metrics) {
	t.Helper()
	cfg := h.srv.cfg
	mod(&cfg)
	logs := &syncBuffer{}
	m := obs.NewMetrics(metrics.NewSet())
	srv, err := New(cfg, Deps{Store: h.st, Blobs: h.blobs, Metrics: m, Now: h.clk.Now,
		Logger:    obs.NewLogger(zerolog.New(logs), obs.ModeServer),
		FreeBytes: func(string) (int64, error) { return h.free.Load(), nil }, LookupModel: lookupTestModel,
		AfterFunc: h.clk.AfterFunc})
	require.NoError(t, err)
	t.Cleanup(srv.Close)
	return srv, logs, m
}

// warnings returns the messages of the warn-level lines in logs.
func warnings(t *testing.T, logs *syncBuffer) []string {
	t.Helper()
	var out []string
	for _, line := range strings.Split(string(logs.Bytes()), "\n") {
		if strings.Contains(line, `"level":"warn"`) {
			out = append(out, line)
		}
	}
	return out
}

func anyContains(lines []string, s string) bool {
	for _, l := range lines {
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}

func TestStartupWarnings(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	idp := oidctest.New(t)
	oidcOn := func(c *Config) {
		c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCClientSecret = "https://wn.example", idp.URL(), "wn", "s3cret-value"
		c.OIDCRequire = []auth.ClaimRequirement{{Name: "groups", Value: "secret-group-value"}}
	}

	srv, logs, _ := newServerOn(t, h, func(c *Config) { oidcOn(c); c.OIDCRequire = nil; c.OIDCAllowAnyUser = true })
	require.NotNil(t, srv.OIDC())
	assert.True(t, anyContains(warnings(t, logs), "--oidc-allow-any-user"), string(logs.Bytes()))
	cfgEv := logs.events(t, obs.EventServerAuthConfig)
	require.Len(t, cfgEv, 2, "config line and the allow-any-user warning")
	assert.Equal(t, "info", cfgEv[0]["level"])
	assert.Equal(t, "warn", cfgEv[1]["level"])
	assert.True(t, srv.PasswordLoginEnabled())

	srv, logs, _ = newServerOn(t, h, func(c *Config) { oidcOn(c); c.DisablePasswordLogin = true })
	assert.False(t, srv.PasswordLoginEnabled())
	assert.Equal(t, "SSO", srv.OIDCName(), "default button label")
	assert.Equal(t, []auth.ClaimRequirement{{Name: "groups", Value: "secret-group-value"}}, srv.OIDCRequire())
	w := warnings(t, logs)
	assert.True(t, anyContains(w, "--disable-password-login"), string(logs.Bytes()))
	assert.False(t, anyContains(w, "--oidc-allow-any-user"))
	all := string(logs.Bytes())
	assert.Contains(t, all, `"oidc_require":["groups"]`, "claim names are logged")
	assert.Contains(t, all, `"oidc_issuer":"`+idp.URL()+`"`)
	assert.Contains(t, all, `"ui_login_methods":["oidc"]`)
	obstest.AssertClean(t, logs.Bytes())
	assert.NotContains(t, all, "secret-group-value", "claim values are never logged")
	assert.NotContains(t, all, "s3cret-value", "the client secret is never logged")

	// An admin linked to another issuer cannot sign in: still a warning.
	sam := ssoUser(t, h, "sam")
	require.NoError(t, h.st.AddGrant(h.ctx, sam.Principal(), api.RoleAdmin, "*", "test"))
	_, logs, _ = newServerOn(t, h, func(c *Config) { oidcOn(c); c.DisablePasswordLogin = true })
	assert.True(t, anyContains(warnings(t, logs), "--disable-password-login"), string(logs.Bytes()))

	var pat *store.User
	require.NoError(t, h.st.InTx(h.ctx, func(tx *store.Tx) error {
		var err error
		pat, err = tx.CreateSSOUser(h.ctx, "pat", store.Identity{Issuer: idp.URL(), Subject: "sub-pat"})
		return err
	}))
	require.NoError(t, h.st.AddGrant(h.ctx, pat.Principal(), api.RoleAdmin, "*", "test"))
	_, logs, _ = newServerOn(t, h, func(c *Config) { oidcOn(c); c.DisablePasswordLogin = true })
	assert.False(t, anyContains(warnings(t, logs), "--disable-password-login"), string(logs.Bytes()))

	srv, logs, _ = newServerOn(t, h, func(*Config) {})
	assert.Nil(t, srv.OIDC(), "not configured")
	assert.Empty(t, warnings(t, logs))

	// A plain-HTTP public URL off loopback sends the code and the session
	// cookie in clear.
	_, logs, _ = newServerOn(t, h, func(c *Config) { oidcOn(c); c.PublicURL = "http://wn.example" })
	w = warnings(t, logs)
	assert.True(t, anyContains(w, `"setting":"--public-url"`), string(logs.Bytes()))
	_, logs, _ = newServerOn(t, h, func(c *Config) { oidcOn(c); c.PublicURL = "http://localhost:8080" })
	assert.False(t, anyContains(warnings(t, logs), `"setting":"--public-url"`), "loopback is fine")
}

func TestOIDCRedirectURL(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	idp := oidctest.New(t)
	srv, _, _ := newServerOn(t, h, func(c *Config) {
		c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCAllowAnyUser = "https://wn.example/", idp.URL(), "wn", true
	})
	require.False(t, srv.OIDC().Ready(), "New does not start discovery")
	require.NoError(t, srv.Start(h.ctx))
	require.Eventually(t, srv.OIDC().Ready, 5*time.Second, 10*time.Millisecond)
	u, err := srv.OIDC().AuthURL("st", "nn", "verifier-verifier-verifier-verifier-verifier")
	require.NoError(t, err)
	assert.Contains(t, u, "redirect_uri=https%3A%2F%2Fwn.example%2Fui%2Foidc%2Fcallback")
}

func TestUsersGauge(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	series := func(method, state string, n int) string {
		return `whisper_users{method="` + method + `",state="` + state + `"} ` + strconv.Itoa(n) + "\n"
	}
	m := h.metricsText()
	assert.Contains(t, m, series("password", "active", 1), "bootstrap admin, set at New")
	assert.Contains(t, m, series("oidc", "active", 0))

	ssoUser(t, h, "sam")
	ops := h.srv.Ops()
	_, err := ops.CreateUser(h.ctx, CLIActor(), api.CreateUserRequest{Username: "pat"})
	require.NoError(t, err)
	m = h.metricsText()
	assert.Contains(t, m, series("password", "active", 2))
	assert.Contains(t, m, series("oidc", "active", 1))

	require.NoError(t, ops.DisableUser(h.ctx, CLIActor(), "sam"))
	m = h.metricsText()
	assert.Contains(t, m, series("oidc", "active", 0))
	assert.Contains(t, m, series("oidc", "disabled", 1))

	require.NoError(t, ops.EnableUser(h.ctx, CLIActor(), "sam"))
	m = h.metricsText()
	assert.Contains(t, m, series("oidc", "active", 1))
	assert.Contains(t, m, series("oidc", "disabled", 0))
}

func TestEnableUser(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	sam := ssoUser(t, h, "sam")
	ops := h.srv.Ops()
	require.NoError(t, ops.DisableUser(h.ctx, CLIActor(), "sam"))
	require.NoError(t, ops.EnableUser(h.ctx, CLIActor(), "sam"))
	u, err := h.st.UserByID(h.ctx, sam.ID)
	require.NoError(t, err)
	assert.Nil(t, u.DisabledAt)
	require.NoError(t, ops.EnableUser(h.ctx, CLIActor(), "sam"), "enabling an enabled user is fine")
	assert.ErrorIs(t, ops.EnableUser(h.ctx, CLIActor(), "nobody"), store.ErrNotFound)
	ch := h.logs.events(t, obs.EventAdminChange)
	var enables int
	for _, e := range ch {
		if e[obs.FieldAction] == "user.enable" {
			enables++
			assert.Equal(t, "user:sam", e[obs.FieldTarget])
		}
	}
	assert.Equal(t, 2, enables, "admin.change logged per enable")
}

func TestStartSessionLogsLogin(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	sam := ssoUser(t, h, "sam")
	_, err := h.srv.StartSession(httptest.NewRecorder(), httptest.NewRequest("POST", "/ui/login", nil), sam, LoginInfo{Method: MethodOIDC, NewUser: true})
	require.NoError(t, err)
	ev := h.logs.events(t, obs.EventAuthLogin)
	require.Len(t, ev, 1)
	assert.Equal(t, "info", ev[0]["level"])
	assert.Equal(t, "oidc", ev[0][obs.FieldMethod])
	assert.Equal(t, "sam", ev[0][obs.FieldUser])
	assert.NotEmpty(t, ev[0][obs.FieldRemote])
	assert.Equal(t, true, ev[0][obs.FieldNewUser])

	_, err = h.srv.StartSession(httptest.NewRecorder(), httptest.NewRequest("POST", "/ui/login", nil), sam,
		LoginInfo{Method: MethodOIDC})
	require.NoError(t, err)
	_, err = h.srv.StartSession(httptest.NewRecorder(), httptest.NewRequest("POST", "/ui/login", nil),
		adminUser(t, h), LoginInfo{Method: MethodPassword})
	require.NoError(t, err)
	ev = h.logs.events(t, obs.EventAuthLogin)
	require.Len(t, ev, 3)
	assert.Equal(t, false, ev[1][obs.FieldNewUser])
	assert.Equal(t, "password", ev[2][obs.FieldMethod])
	assert.NotContains(t, ev[2], obs.FieldNewUser, "new_user is for OIDC sign-ins only")
}

func adminUser(t *testing.T, h *harness) *store.User {
	t.Helper()
	u, err := h.st.UserByUsername(h.ctx, "admin")
	require.NoError(t, err)
	return u
}

// TestStartSessionRefusesPasswordWhenDisabled: the password-login gate is
// enforced server-side, before any session or audit write.
func TestStartSessionRefusesPasswordWhenDisabled(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	idp := oidctest.New(t)
	srv, logs, _ := newServerOn(t, h, func(c *Config) {
		c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCAllowAnyUser = "https://wn.example", idp.URL(), "wn", true
		c.DisablePasswordLogin = true
	})
	mark := h.auditMark()
	rec := httptest.NewRecorder()
	sess, err := srv.StartSession(rec, httptest.NewRequest("POST", "/ui/login", nil), adminUser(t, h),
		LoginInfo{Method: MethodPassword})
	assert.ErrorIs(t, err, ErrPasswordLoginDisabled)
	assert.Nil(t, sess)
	status, _ := ErrorStatus(err)
	assert.Equal(t, 403, status)
	assert.Equal(t, mark, h.auditMark(), "no audit entry")
	assert.Empty(t, rec.Result().Cookies(), "no session cookie")
	assert.Empty(t, logs.events(t, obs.EventAuthLogin))

	sam := ssoUser(t, h, "sam")
	_, err = srv.StartSession(httptest.NewRecorder(), httptest.NewRequest("POST", "/ui/login", nil), sam,
		LoginInfo{Method: MethodOIDC})
	require.NoError(t, err, "SSO sign-in still works")
}

// TestUsersGaugeSelfHeals: the periodic stats refresh picks up changes made
// outside the server's Ops (e.g. the offline admin command).
func TestUsersGaugeSelfHeals(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ssoUser(t, h, "sam") // straight to the store: no refresh
	assert.Contains(t, h.metricsText(), `whisper_users{method="oidc",state="active"} 0`+"\n")
	h.srv.refreshStats(h.ctx)
	assert.Contains(t, h.metricsText(), `whisper_users{method="oidc",state="active"} 1`+"\n")
}

func TestChangePasswordRefusesUnverified(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	sam := ssoUser(t, h, "sam")
	err := h.srv.ChangePassword(h.ctx, sam, "", "a-brand-new-password")
	assert.ErrorIs(t, err, ErrBadCredentials)
	u, err := h.st.UserByID(h.ctx, sam.ID)
	require.NoError(t, err)
	assert.Empty(t, u.PasswordHash, "an SSO user never gains a password")
}
