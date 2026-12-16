package oidc

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/VictoriaMetrics/metrics"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/deweysasser/whisper-network/internal/auth/oidc/oidctest"
	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/obs/obstest"
)

const (
	testClientID = "whisper-client"
	testRedirect = "https://whisper.example/ui/oidc/callback"
)

// syncBuffer is a log sink safe to read while the discovery goroutine writes.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

type harness struct {
	fake *oidctest.Fake
	p    *Provider
	m    *obs.Metrics
	logs *syncBuffer
	ctx  context.Context
}

func setup(t *testing.T, f *oidctest.Fake, cfg Config, tune *tuning) *harness {
	t.Helper()
	if cfg.Issuer == "" {
		cfg.Issuer = f.URL()
	}
	if cfg.ClientID == "" {
		cfg.ClientID = testClientID
	}
	cfg.ClientSecret = "s3cret-client-secret"
	cfg.RedirectURL = testRedirect
	logs := &syncBuffer{}
	log := obs.NewLogger(zerolog.New(logs), obs.ModeServer)
	m := obs.NewMetrics(metrics.NewSet())
	ctx, cancel := context.WithCancel(context.Background())
	var p *Provider
	if tune != nil {
		p = newProvider(ctx, cfg, log, m, *tune)
	} else {
		p = New(ctx, cfg, log, m)
	}
	t.Cleanup(func() {
		cancel()
		select {
		case <-p.done:
		case <-time.After(5 * time.Second):
			t.Error("discovery goroutine did not stop after ctx cancel")
		}
		obstest.AssertClean(t, []byte(logs.String()))
	})
	return &harness{fake: f, p: p, m: m, logs: logs, ctx: ctx}
}

func ready(t *testing.T, f *oidctest.Fake) *harness {
	t.Helper()
	h := setup(t, f, Config{}, nil)
	require.Eventually(t, h.p.Ready, 5*time.Second, 5*time.Millisecond)
	return h
}

type flowSecrets struct{ state, nonce, verifier, code string }

// login runs start → IdP → callback and returns the exchange result.
func (h *harness) login(t *testing.T, mutate func(*flowSecrets)) (*Identity, error, flowSecrets) {
	t.Helper()
	s := flowSecrets{state: "state-" + randTest(), nonce: "nonce-" + randTest(), verifier: "verifier-" + randTest() + randTest()}
	u, err := h.p.AuthURL(s.state, s.nonce, s.verifier)
	require.NoError(t, err)
	code, state := h.fake.Authorize(u)
	require.Equal(t, s.state, state)
	s.code = code
	if mutate != nil {
		mutate(&s)
	}
	id, err := h.p.Exchange(context.Background(), s.code, s.verifier, s.nonce)
	return id, err, s
}

func randTest() string { return rand.Text() }

func scrape(t *testing.T, m *obs.Metrics) string {
	t.Helper()
	srv := httptest.NewServer(m.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

// assertNoSecrets checks that none of the flow's secrets reached the logs.
func assertNoSecrets(t *testing.T, logs string, s flowSecrets, extra ...string) {
	t.Helper()
	for _, v := range append([]string{s.state, s.nonce, s.verifier, s.code, "s3cret-client-secret", oidctest.DefaultSubject}, extra...) {
		if v != "" {
			assert.NotContains(t, logs, v)
		}
	}
}

func TestExchangeHappyPath(t *testing.T) {
	f := oidctest.New(t)
	f.SetClaims(map[string]any{
		"email": "dewey@example.com", "email_verified": true,
		"name": "Dewey S", "preferred_username": "dewey",
	})
	h := ready(t, f)
	id, err, s := h.login(t, nil)
	require.NoError(t, err)
	assert.Equal(t, f.URL(), id.Issuer)
	assert.Equal(t, oidctest.DefaultSubject, id.Subject)
	assert.Equal(t, "dewey@example.com", id.Email)
	assert.True(t, id.EmailVerified)
	assert.Equal(t, "Dewey S", id.Name)
	assert.Equal(t, "dewey", id.PreferredUsername)
	assert.Equal(t, "dewey", id.Claims["preferred_username"])

	out := scrape(t, h.m)
	assert.Contains(t, out, "whisper_oidc_provider_ready 1\n")
	assert.Contains(t, out, `whisper_oidc_idp_seconds_count{op="discovery"} 1`)
	assert.Contains(t, out, `whisper_oidc_idp_seconds_count{op="exchange"} 1`)
	assert.Contains(t, out, `whisper_oidc_idp_seconds_count{op="userinfo"} 1`)
	assert.NotContains(t, out, "whisper_oidc_idp_errors_total")
	assertNoSecrets(t, h.logs.String(), s, "dewey@example.com", "Dewey S")
}

func TestExchangeRejects(t *testing.T) {
	cases := []struct {
		name    string
		fake    func(*oidctest.Fake)
		flow    func(*flowSecrets)
		kind    string
		idpErr  string // expected whisper_oidc_idp_errors_total series, if any
		idpLogs bool
	}{
		{name: "wrong nonce", fake: func(f *oidctest.Fake) { f.SetNonceOverride("attacker-nonce") }, kind: obs.LoginOIDCToken},
		{name: "wrong audience", fake: func(f *oidctest.Fake) { f.SetAudience("other-client") }, kind: obs.LoginOIDCToken},
		{name: "expired token", fake: func(f *oidctest.Fake) { f.SetExpiry(-time.Minute) }, kind: obs.LoginOIDCToken},
		{
			name: "wrong PKCE verifier", flow: func(s *flowSecrets) { s.verifier = "a-different-verifier-value-0123456789" },
			kind: obs.LoginOIDCExchange, idpErr: `whisper_oidc_idp_errors_total{op="exchange",kind="http_status"} 1`, idpLogs: true,
		},
		{
			name: "replayed code", flow: func(s *flowSecrets) { s.code = "not-a-code-the-idp-issued" },
			kind: obs.LoginOIDCExchange, idpErr: `whisper_oidc_idp_errors_total{op="exchange",kind="http_status"} 1`, idpLogs: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := oidctest.New(t)
			if tc.fake != nil {
				tc.fake(f)
			}
			h := ready(t, f)
			id, err, s := h.login(t, tc.flow)
			require.Error(t, err)
			assert.Nil(t, id)
			var oe *Error
			require.True(t, errors.As(err, &oe), "want *Error, got %T", err)
			assert.Equal(t, tc.kind, oe.Kind)
			assert.NotEmpty(t, oe.Op)
			out := scrape(t, h.m)
			logs := h.logs.String()
			if tc.idpErr != "" {
				assert.Contains(t, out, tc.idpErr)
			} else {
				assert.NotContains(t, out, "whisper_oidc_idp_errors_total")
			}
			if tc.idpLogs {
				assert.Contains(t, logs, `"event":"oidc.idp_error"`)
				assert.Contains(t, logs, `"op":"exchange"`)
				assert.Contains(t, logs, `"status":400`)
				assert.Contains(t, logs, `"error":"invalid_grant: `)
			} else {
				assert.NotContains(t, logs, "oidc.idp_error")
			}
			assertNoSecrets(t, logs, s, "attacker-nonce")
		})
	}
}

func TestExchangeEmailVerifiedString(t *testing.T) {
	for _, tc := range []struct {
		v    any
		want bool
	}{{"true", true}, {"yes", false}, {true, true}, {false, false}, {"TRUE", false}, {nil, false}} {
		f := oidctest.New(t)
		c := map[string]any{"email": "a@example.com"}
		if tc.v != nil {
			c["email_verified"] = tc.v
		}
		f.SetClaims(c)
		h := ready(t, f)
		id, err, _ := h.login(t, nil)
		require.NoError(t, err)
		assert.Equal(t, tc.want, id.EmailVerified, "email_verified=%v", tc.v)
	}
}

func TestExchangeUserinfoFallback(t *testing.T) {
	f := oidctest.New(t)
	f.SetClaims(map[string]any{"name": "Token Name"})
	f.SetUserinfo(map[string]any{
		"groups": []string{"staff", "audio"}, "name": "Userinfo Name",
		"email": "ui@example.com", "email_verified": "true",
	})
	h := ready(t, f)
	id, err, _ := h.login(t, nil)
	require.NoError(t, err)
	assert.Equal(t, []any{"staff", "audio"}, id.Claims["groups"])
	assert.Equal(t, "Token Name", id.Claims["name"], "token claim wins on conflict")
	assert.Equal(t, "Token Name", id.Name)
	assert.Equal(t, "ui@example.com", id.Email, "email from userinfo when absent from the token")
	assert.True(t, id.EmailVerified)
	assert.Equal(t, oidctest.DefaultSubject, id.Subject)
}

func TestProviderNotReadyThenReady(t *testing.T) {
	f := oidctest.New(t)
	f.FailDiscovery(true)
	h := setup(t, f, Config{}, nil)

	require.Eventually(t, func() bool { return strings.Contains(h.logs.String(), `"level":"warn"`) },
		5*time.Second, 5*time.Millisecond)
	assert.False(t, h.p.Ready())
	_, err := h.p.AuthURL("s", "n", "v")
	assert.ErrorIs(t, err, ErrUnavailable)
	_, err = h.p.Exchange(context.Background(), "c", "v", "n")
	assert.ErrorIs(t, err, ErrUnavailable)
	out := scrape(t, h.m)
	assert.Contains(t, out, "whisper_oidc_provider_ready 0\n")
	assert.Contains(t, out, `whisper_oidc_idp_errors_total{op="discovery",kind="http_status"}`)

	f.FailDiscovery(false)
	require.Eventually(t, h.p.Ready, 5*time.Second, 5*time.Millisecond)
	assert.Contains(t, scrape(t, h.m), "whisper_oidc_provider_ready 1\n")
	_, err = h.p.AuthURL("s", "n", "v")
	assert.NoError(t, err)

	lines := strings.Split(strings.TrimSpace(h.logs.String()), "\n")
	require.GreaterOrEqual(t, len(lines), 2)
	warn, info := lines[0], lines[len(lines)-1]
	assert.Contains(t, warn, `"event":"oidc.provider"`)
	assert.Contains(t, warn, `"level":"warn"`)
	assert.Contains(t, warn, `"attempt":1`)
	assert.Contains(t, warn, `"outcome":"http_status"`)
	assert.Contains(t, warn, `"issuer":"`+f.URL()+`"`)
	assert.Contains(t, warn, `"error":"`)
	assert.Contains(t, info, `"event":"oidc.provider"`)
	assert.Contains(t, info, `"level":"info"`)
	assert.Contains(t, info, `"outcome":"ok"`)
	assert.Contains(t, info, `"duration_ms":`)
}

func TestDiscoveryErrorAfterLongFailure(t *testing.T) {
	f := oidctest.New(t)
	f.FailDiscovery(true)
	h := setup(t, f, Config{}, &tuning{initial: time.Millisecond, max: 2 * time.Millisecond, errorAfter: 20 * time.Millisecond})
	require.Eventually(t, func() bool {
		return strings.Contains(h.logs.String(), `"level":"error"`)
	}, 5*time.Second, 5*time.Millisecond)
	first := strings.SplitN(h.logs.String(), "\n", 2)[0]
	assert.Contains(t, first, `"level":"warn"`)
	assert.False(t, h.p.Ready())
}

func TestDiscoveryStopsOnCancel(t *testing.T) {
	f := oidctest.New(t)
	f.FailDiscovery(true)
	logs := &syncBuffer{}
	ctx, cancel := context.WithCancel(context.Background())
	p := New(ctx, Config{Issuer: f.URL(), ClientID: testClientID, RedirectURL: testRedirect},
		zerolog.New(logs), obs.NewMetrics(metrics.NewSet()))
	cancel()
	select {
	case <-p.done:
	case <-time.After(3 * time.Second):
		t.Fatal("discovery goroutine still running after cancel")
	}
	assert.False(t, p.Ready())
}

func TestAuthURLHasPKCEAndNonce(t *testing.T) {
	f := oidctest.New(t)
	h := setup(t, f, Config{Scopes: []string{"email", "groups"}}, nil)
	require.Eventually(t, h.p.Ready, 5*time.Second, 5*time.Millisecond)
	raw, err := h.p.AuthURL("the-state", "the-nonce", "the-verifier")
	require.NoError(t, err)
	u, err := url.Parse(raw)
	require.NoError(t, err)
	q := u.Query()
	assert.Equal(t, f.URL()+"/authorize", u.Scheme+"://"+u.Host+u.Path)
	assert.Equal(t, "S256", q.Get("code_challenge_method"))
	sum := sha256.Sum256([]byte("the-verifier"))
	assert.Equal(t, base64.RawURLEncoding.EncodeToString(sum[:]), q.Get("code_challenge"))
	assert.Empty(t, q.Get("code_verifier"))
	assert.Equal(t, "the-nonce", q.Get("nonce"))
	assert.Equal(t, "the-state", q.Get("state"))
	assert.Equal(t, "code", q.Get("response_type"))
	assert.Equal(t, testClientID, q.Get("client_id"))
	assert.Equal(t, testRedirect, q.Get("redirect_uri"))
	scopes := strings.Fields(q.Get("scope"))
	assert.Contains(t, scopes, "openid")
	assert.Contains(t, scopes, "groups")
	assert.Equal(t, "openid", scopes[0])
}

func TestDefaultScopes(t *testing.T) {
	assert.Equal(t, []string{"openid", "email", "profile"}, scopes(nil))
	assert.Equal(t, []string{"openid", "email"}, scopes([]string{"email", "openid"}))
}

func TestIdPErrorText(t *testing.T) {
	assert.Equal(t, "access_denied", IdPErrorText("access_denied", ""))
	long := strings.Repeat("é", 300)
	got := IdPErrorText("invalid_grant", long)
	assert.True(t, strings.HasPrefix(got, "invalid_grant: "))
	assert.Equal(t, 200, len([]rune(strings.TrimPrefix(got, "invalid_grant: "))))
}
