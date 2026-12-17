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
	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/deweysasser/whisper-network/internal/auth/oidc/oidctest"
	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/obs/obstest"
)

const (
	testSecret   = "s3cret-client-secret"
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
	cfg.ClientSecret = testSecret
	cfg.RedirectURL = testRedirect
	f.SetClientCredentials(cfg.ClientID, cfg.ClientSecret)
	logs := &syncBuffer{}
	log := obs.NewLogger(zerolog.New(logs), obs.ModeServer)
	m := obs.NewMetrics(metrics.NewSet())
	ctx, cancel := context.WithCancel(context.Background())
	var p *Provider
	if tune != nil {
		p = newProvider(cfg, log, m, *tune)
	} else {
		p = New(cfg, log, m)
	}
	done := discover(ctx, p)
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("discovery goroutine did not stop after ctx cancel")
		}
		obstest.AssertClean(t, []byte(logs.String()))
	})
	return &harness{fake: f, p: p, m: m, logs: logs, ctx: ctx}
}

// discover runs p.Discover on its own goroutine and returns a channel
// closed when it returns.
func discover(ctx context.Context, p *Provider) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		p.Discover(ctx)
	}()
	return done
}

// fastTuning retries discovery every few milliseconds and never escalates
// to error level within a test.
var fastTuning = tuning{initial: time.Millisecond, max: 5 * time.Millisecond, errorAfter: time.Hour}

func ready(t *testing.T, f *oidctest.Fake) *harness {
	t.Helper()
	h := setup(t, f, Config{}, nil)
	require.Eventually(t, h.p.Ready, 5*time.Second, 5*time.Millisecond)
	return h
}

type flowSecrets struct{ state, nonce, verifier, code, idToken, accessToken string }

// login runs start → IdP → callback and returns the exchange result.
func (h *harness) login(t *testing.T, mutate func(*flowSecrets)) (*Identity, flowSecrets, error) {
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
	s.idToken, s.accessToken = h.fake.LastTokens()
	return id, s, err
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
	for _, v := range append([]string{s.state, s.nonce, s.verifier, s.code, testSecret,
		oidctest.DefaultSubject, s.idToken, s.accessToken}, extra...) {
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
	id, s, err := h.login(t, nil)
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
	assert.Contains(t, out, `whisper_oidc_idp_seconds_count{op="discovery"} 1`+"\n")
	assert.Contains(t, out, `whisper_oidc_idp_seconds_count{op="exchange"} 1`+"\n")
	assert.Contains(t, out, `whisper_oidc_idp_seconds_count{op="userinfo"} 1`+"\n")
	assert.NotContains(t, out, "whisper_oidc_idp_errors_total")
	require.NotEmpty(t, s.idToken)
	require.NotEmpty(t, s.accessToken)
	assertNoSecrets(t, h.logs.String(), s, "dewey@example.com", "Dewey S")
}

func TestExchangeRejects(t *testing.T) {
	cases := []struct {
		name   string
		fake   func(*oidctest.Fake) // applied once the provider is ready
		flow   func(*flowSecrets)
		kind   string
		idpErr string   // expected whisper_oidc_idp_errors_total series, if any
		logs   []string // expected in the oidc.idp_error line; nil means no such line
	}{
		{name: "wrong nonce", fake: func(f *oidctest.Fake) { f.SetNonceOverride("attacker-nonce") }, kind: KindToken},
		{name: "wrong audience", fake: func(f *oidctest.Fake) { f.SetAudience("other-client") }, kind: KindToken},
		{name: "expired token", fake: func(f *oidctest.Fake) { f.SetExpiry(-time.Minute) }, kind: KindToken},
		{name: "wrong issuer", fake: func(f *oidctest.Fake) { f.SetIssuer("https://evil.example") }, kind: KindToken},
		{name: "foreign signing key", fake: func(f *oidctest.Fake) { f.SignWithForeignKey(true) }, kind: KindToken},
		{
			name: "no id token", fake: func(f *oidctest.Fake) { f.OmitIDToken(true) }, kind: KindToken,
			idpErr: `whisper_oidc_idp_errors_total{op="exchange",kind="invalid_response"} 1` + "\n",
			logs:   []string{`"status":200`, `"error":"token response has no id_token"`},
		},
		{
			name: "wrong PKCE verifier", flow: func(s *flowSecrets) { s.verifier = "a-different-verifier-value-0123456789" },
			kind: KindExchange, idpErr: `whisper_oidc_idp_errors_total{op="exchange",kind="http_status"} 1` + "\n",
			logs: []string{`"status":400`, `"error":"invalid_grant: `},
		},
		{
			name: "unknown code", flow: func(s *flowSecrets) { s.code = "not-a-code-the-idp-issued" },
			kind: KindExchange, idpErr: `whisper_oidc_idp_errors_total{op="exchange",kind="http_status"} 1` + "\n",
			logs: []string{`"status":400`, `"error":"invalid_grant: `},
		},
		{
			name: "wrong client secret", fake: func(f *oidctest.Fake) { f.SetClientCredentials(testClientID, "another-secret") },
			kind: KindExchange, idpErr: `whisper_oidc_idp_errors_total{op="exchange",kind="http_status"} 1` + "\n",
			logs: []string{`"status":401`, `"error":"invalid_client: `},
		},
		{
			name: "token endpoint 500", fake: func(f *oidctest.Fake) { f.FailToken(http.StatusInternalServerError) },
			kind: KindExchange, idpErr: `whisper_oidc_idp_errors_total{op="exchange",kind="http_status"} 1` + "\n",
			logs: []string{`"status":500`, `"error":"http_500"`},
		},
		{
			name: "token endpoint unreachable", fake: func(f *oidctest.Fake) { f.DropToken(true) },
			kind: KindExchange, idpErr: `whisper_oidc_idp_errors_total{op="exchange",kind="network"} 1` + "\n",
			logs: []string{`"op":"exchange"`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := oidctest.New(t)
			h := ready(t, f)
			if tc.fake != nil {
				tc.fake(f)
			}
			id, s, err := h.login(t, tc.flow)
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
			if tc.logs != nil {
				assert.Contains(t, logs, `"event":"oidc.idp_error"`)
				assert.Contains(t, logs, `"op":"exchange"`)
				for _, want := range tc.logs {
					assert.Contains(t, logs, want)
				}
				assert.NotContains(t, logs, "token failure", "the IdP's response body is not logged")
			} else {
				assert.NotContains(t, logs, "oidc.idp_error")
			}
			assertNoSecrets(t, logs, s, "attacker-nonce", "another-secret")
		})
	}
}

func TestExchangeEmptySubject(t *testing.T) {
	f := oidctest.New(t)
	f.SetClaims(map[string]any{"sub": ""})
	h := ready(t, f)
	id, _, err := h.login(t, nil)
	assert.Nil(t, id)
	var oe *Error
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, KindToken, oe.Kind)
	assert.Equal(t, OpVerify, oe.Op)
	assert.Equal(t, "oidc verify: token: id token has no subject", err.Error())
}

// TestResponseBodyCap: IdP responses are cut off past 1 MiB.
func TestResponseBodyCap(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := maxBody
		if r.URL.Path == "/big" {
			n++
		}
		_, _ = w.Write(bytes.Repeat([]byte("x"), n))
	}))
	defer srv.Close()
	c := httpClient(nil)
	get := func(path string) ([]byte, error) {
		resp, err := c.Get(srv.URL + path)
		require.NoError(t, err)
		defer resp.Body.Close()
		return io.ReadAll(resp.Body)
	}
	b, err := get("/ok")
	require.NoError(t, err)
	assert.Len(t, b, maxBody)
	b, err = get("/big")
	assert.ErrorIs(t, err, errBodyTooLarge)
	assert.Len(t, b, maxBody, "never more than the cap")
}

// TestExchangeUserinfoTooLarge: an oversized userinfo answer is an
// invalid response.
func TestExchangeUserinfoTooLarge(t *testing.T) {
	f := oidctest.New(t)
	f.SetUserinfo(map[string]any{"padding": strings.Repeat("p", maxBody)})
	h := ready(t, f)
	id, _, err := h.login(t, nil)
	assert.Nil(t, id)
	var oe *Error
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, KindExchange, oe.Kind)
	assert.Equal(t, OpUserinfo, oe.Op)
	assert.Contains(t, scrape(t, h.m), `whisper_oidc_idp_errors_total{op="userinfo",kind="invalid_response"} 1`+"\n")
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
		id, _, err := h.login(t, nil)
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
	id, _, err := h.login(t, nil)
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
	h := setup(t, f, Config{}, &fastTuning)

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
	p := New(Config{Issuer: f.URL(), ClientID: testClientID, RedirectURL: testRedirect},
		zerolog.New(logs), obs.NewMetrics(metrics.NewSet()))
	done := discover(ctx, p)
	cancel()
	select {
	case <-done:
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
	assert.Equal(t, []string{"openid", "email", "groups"}, scopes([]string{" email ", "", "openid", "email", "groups "}),
		"trimmed, empty and repeated dropped")
}

func TestIdPErrorText(t *testing.T) {
	assert.Equal(t, "access_denied", IdPErrorText("access_denied", ""))
	long := strings.Repeat("é", 300)
	got := IdPErrorText("invalid_grant", long)
	assert.True(t, strings.HasPrefix(got, "invalid_grant: "))
	assert.Equal(t, 200, len([]rune(strings.TrimPrefix(got, "invalid_grant: "))))
	longCode := strings.Repeat("c", 100)
	assert.Equal(t, strings.Repeat("c", 64), IdPErrorText(longCode, ""))
	got = IdPErrorText(longCode, long)
	assert.Equal(t, strings.Repeat("c", 64)+": "+strings.Repeat("é", 200), got)
}

func TestErrorTextHoldsNoClaimValues(t *testing.T) {
	f := oidctest.New(t)
	f.SetAudience("audience-value-xyzzy")
	h := ready(t, f)
	_, _, err := h.login(t, nil)
	var oe *Error
	require.ErrorAs(t, err, &oe)
	assert.NotContains(t, err.Error(), "audience-value-xyzzy")
	assert.NotContains(t, err.Error(), f.URL())
	assert.Equal(t, "oidc verify: token: id token verification failed", err.Error())
	// The underlying go-oidc error stays reachable for debugging.
	require.NotNil(t, errors.Unwrap(err))
	assert.Contains(t, errors.Unwrap(err).Error(), "audience")

	f2 := oidctest.New(t)
	f2.SetExpiry(-time.Minute)
	h2 := ready(t, f2)
	_, _, err = h2.login(t, nil)
	assert.Equal(t, "oidc verify: token: id token expired", err.Error())
	var exp *gooidc.TokenExpiredError
	assert.ErrorAs(t, err, &exp)

	f3 := oidctest.New(t)
	f3.SetNonceOverride("other-nonce")
	h3 := ready(t, f3)
	_, _, err = h3.login(t, nil)
	assert.Equal(t, "oidc verify: token: nonce mismatch", err.Error())
}

func TestExchangeReplayedCode(t *testing.T) {
	h := ready(t, oidctest.New(t))
	_, first, err := h.login(t, nil)
	require.NoError(t, err)
	_, err = h.p.Exchange(context.Background(), first.code, first.verifier, first.nonce)
	var oe *Error
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, KindExchange, oe.Kind)
	assert.Equal(t, OpExchange, oe.Op)
	assertNoSecrets(t, h.logs.String(), first)
}

func TestExchangeWithoutUserinfoEndpoint(t *testing.T) {
	f := oidctest.New(t)
	f.SetUserinfoAdvertised(false)
	f.SetClaims(map[string]any{"email": "t@example.com", "email_verified": true, "preferred_username": "tok"})
	f.SetUserinfo(map[string]any{"groups": []string{"x"}})
	h := ready(t, f)
	id, _, err := h.login(t, nil)
	require.NoError(t, err)
	assert.Equal(t, "t@example.com", id.Email)
	assert.True(t, id.EmailVerified)
	assert.Equal(t, "tok", id.PreferredUsername)
	assert.NotContains(t, id.Claims, "groups")
	assert.NotContains(t, scrape(t, h.m), `op="userinfo"`)
}

func TestExchangeUserinfoSubjectMismatch(t *testing.T) {
	f := oidctest.New(t)
	f.SetUserinfoSubject("someone-else-entirely")
	h := ready(t, f)
	id, s, err := h.login(t, nil)
	assert.Nil(t, id)
	var oe *Error
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, KindToken, oe.Kind)
	assert.Equal(t, OpUserinfo, oe.Op)
	assert.NotContains(t, err.Error(), "someone-else-entirely")
	assert.Contains(t, scrape(t, h.m), `whisper_oidc_idp_errors_total{op="userinfo",kind="invalid_response"} 1`+"\n")
	assertNoSecrets(t, h.logs.String(), s, "someone-else-entirely")
}

// A failed userinfo call refuses the sign-in as an IdP failure
// (oidc_exchange): the claim gate may need userinfo claims.
func TestExchangeUserinfoHTTPFailure(t *testing.T) {
	f := oidctest.New(t)
	f.FailUserinfo(http.StatusInternalServerError)
	h := ready(t, f)
	id, s, err := h.login(t, nil)
	assert.Nil(t, id)
	var oe *Error
	require.ErrorAs(t, err, &oe)
	assert.Equal(t, KindExchange, oe.Kind)
	assert.Equal(t, OpUserinfo, oe.Op)
	assert.Contains(t, scrape(t, h.m), `whisper_oidc_idp_errors_total{op="userinfo",kind="http_status"} 1`+"\n")
	logs := h.logs.String()
	assert.Contains(t, logs, `"event":"oidc.idp_error"`)
	assert.Contains(t, logs, `"op":"userinfo"`)
	assert.Contains(t, logs, `"status":500`)
	assert.NotContains(t, logs, "userinfo failure", "IdP response body is not logged")
	assertNoSecrets(t, logs, s)
}

func TestAuthURLRequiresParams(t *testing.T) {
	h := ready(t, oidctest.New(t))
	for _, args := range [][3]string{{"", "n", "v"}, {"s", "", "v"}, {"s", "n", ""}} {
		u, err := h.p.AuthURL(args[0], args[1], args[2])
		assert.ErrorIs(t, err, ErrMissingParam, "%q", args)
		assert.Empty(t, u)
	}
	assert.Equal(t, "authorize", OpAuthorize)
}
