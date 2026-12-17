package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/deweysasser/whisper-network/internal/api"
	"github.com/deweysasser/whisper-network/internal/auth"
	"github.com/deweysasser/whisper-network/internal/auth/oidc"
	"github.com/deweysasser/whisper-network/internal/auth/oidc/oidctest"
	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/store"
)

const testIssuer = "https://idp.example"

func oidcIdentity(subject, preferred string) *oidc.Identity {
	return &oidc.Identity{Issuer: testIssuer, Subject: subject, Email: preferred + "@corp.example",
		EmailVerified: true, Name: "Display " + preferred, PreferredUsername: preferred,
		Claims: map[string]any{"sub": subject, "groups": []any{"wn"}}}
}

// userCreates returns the user.create audit entries written after mark.
func userCreates(h *harness, mark int64) []store.AuditEntry {
	h.t.Helper()
	var out []store.AuditEntry
	for _, e := range h.auditSince(mark) {
		if e.Action == "user.create" {
			out = append(out, e)
		}
	}
	return out
}

func TestOIDCSignInCreates(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := oidcIdentity("subject-0xC0FFEE", "alice")
	mark := h.auditMark()

	u, created, err := h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "alice", u.Username)
	assert.Empty(t, u.PasswordHash, "SSO users have no password")
	assert.False(t, u.MustChangePassword)
	assert.Nil(t, u.DisabledAt)

	gs, err := h.st.GrantsFor(h.ctx, u.Principal())
	require.NoError(t, err)
	assert.Empty(t, gs, "a new SSO user has no grants")

	ident, err := h.st.IdentityByUser(h.ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, testIssuer, ident.Issuer)
	assert.Equal(t, "subject-0xC0FFEE", ident.Subject)
	assert.Equal(t, "alice@corp.example", ident.Email)
	assert.Equal(t, "Display alice", ident.Name)
	require.NotNil(t, ident.LastLoginAt, "the first sign-in is recorded")

	all := h.auditSince(mark)
	require.Len(t, all, 1, "only user.create; the session's auth.login is the UI's")
	e := all[0]
	assert.Equal(t, "user.create", e.Action)
	assert.Equal(t, "user:alice", e.Actor, "the actor is the new user")
	assert.Equal(t, "user:alice", e.Target)
	var d map[string]any
	require.NoError(t, json.Unmarshal([]byte(e.Detail), &d))
	assert.Equal(t, map[string]any{"via": "oidc", "issuer": testIssuer}, d)
	for _, secret := range []string{"subject-0xC0FFEE", "corp.example", "Display"} {
		assert.NotContains(t, e.Detail, secret)
	}

	logs := string(h.logs.Bytes())
	assert.Contains(t, logs, `"action":"user.create"`, "user.create is logged as admin.change")
	for _, secret := range []string{"subject-0xC0FFEE", "corp.example", "Display alice"} {
		assert.NotContains(t, logs, secret)
	}

	m := h.metricsText()
	assert.Contains(t, m, "whisper_oidc_users_created_total 1\n")
	assert.Contains(t, m, `whisper_users{method="oidc",state="active"} 1`+"\n")
}

func TestOIDCSignInExisting(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := oidcIdentity("sub-1", "bob")
	u1, created, err := h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	require.True(t, created)
	first, err := h.st.IdentityByUser(h.ctx, u1.ID)
	require.NoError(t, err)

	h.clk.Advance(time.Hour)
	mark := h.auditMark()
	again := *id
	again.Email, again.Name, again.PreferredUsername = "robert@new.example", "Robert", "robert"
	u2, created, err := h.srv.Ops().OIDCSignIn(h.ctx, &again)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, u1.ID, u2.ID)
	assert.Equal(t, "bob", u2.Username, "the username is fixed at creation")
	assert.Empty(t, h.auditSince(mark), "a returning sign-in writes no audit here")

	ident, err := h.st.IdentityByUser(h.ctx, u1.ID)
	require.NoError(t, err)
	assert.Equal(t, "robert@new.example", ident.Email)
	assert.Equal(t, "Robert", ident.Name)
	require.NotNil(t, ident.LastLoginAt)
	assert.True(t, ident.LastLoginAt.After(*first.LastLoginAt), "last_login_at advances")
	assert.Contains(t, h.metricsText(), "whisper_oidc_users_created_total 1\n")
}

func TestOIDCSignInNeverMatchesByName(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	_, err := h.srv.Ops().CreateUser(h.ctx, CLIActor(), api.CreateUserRequest{Username: "dewey", Password: "a-long-password"})
	require.NoError(t, err)
	pw, err := h.st.UserByUsername(h.ctx, "dewey")
	require.NoError(t, err)

	mark := h.auditMark()
	u, created, err := h.srv.Ops().OIDCSignIn(h.ctx, oidcIdentity("sub-dewey", "dewey"))
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "dewey-2", u.Username)
	assert.NotEqual(t, pw.ID, u.ID)
	cs := userCreates(h, mark)
	require.Len(t, cs, 1)
	assert.Equal(t, "user:dewey-2", cs[0].Actor, "the actor is the candidate that was created")

	_, err = h.st.IdentityByUser(h.ctx, pw.ID)
	assert.ErrorIs(t, err, store.ErrNotFound, "the password user is never linked")
}

func TestOIDCSignInDisabled(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := oidcIdentity("sub-carol", "carol")
	u, _, err := h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	before, err := h.st.IdentityByUser(h.ctx, u.ID)
	require.NoError(t, err)
	require.NoError(t, h.srv.Ops().DisableUser(h.ctx, CLIActor(), "carol"))

	h.clk.Advance(time.Hour)
	mark := h.auditMark()
	again := *id
	again.Email = "changed@corp.example"
	got, created, err := h.srv.Ops().OIDCSignIn(h.ctx, &again)
	require.ErrorIs(t, err, ErrUserDisabled)
	var refused *SignInRefused
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, &SignInRefused{Outcome: obs.LoginDisabled, Username: "carol"}, refused)
	assert.Nil(t, got)
	assert.False(t, created)
	assert.Empty(t, h.auditSince(mark))

	after, err := h.st.UserByID(h.ctx, u.ID)
	require.NoError(t, err)
	assert.NotNil(t, after.DisabledAt, "the IdP never re-enables a user")
	ident, err := h.st.IdentityByUser(h.ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, before.Email, ident.Email, "a refused sign-in changes nothing")
	assert.Equal(t, before.LastLoginAt, ident.LastLoginAt)
}

func TestOIDCSignInUnverifiedEmail(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := oidcIdentity("sub-dave", "dave")
	id.EmailVerified = false
	u, created, err := h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	require.True(t, created)
	ident, err := h.st.IdentityByUser(h.ctx, u.ID)
	require.NoError(t, err)
	assert.Empty(t, ident.Email, "an unverified email is not stored on create")

	// A verified email later is stored; unverified again clears it.
	id.EmailVerified = true
	_, _, err = h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	ident, err = h.st.IdentityByUser(h.ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, "dave@corp.example", ident.Email)

	id.EmailVerified = false
	_, _, err = h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	ident, err = h.st.IdentityByUser(h.ctx, u.ID)
	require.NoError(t, err)
	assert.Empty(t, ident.Email, "an unverified email is stored as NULL on touch")
}

func TestOIDCSignInDerivedUsername(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := &oidc.Identity{Issuer: testIssuer, Subject: "opaque-subject"}
	u, created, err := h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	require.True(t, created)
	assert.True(t, strings.HasPrefix(u.Username, "oidc-"), u.Username)
	assert.True(t, store.ValidQueueName(u.Username), u.Username)
}

func TestOIDCSignInUsernamesExhausted(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	for n := 1; n <= 20; n++ {
		name := "erin"
		if n > 1 {
			name = fmt.Sprintf("erin-%d", n)
		}
		_, err := h.st.CreateUser(h.ctx, name, "x", false)
		require.NoError(t, err)
	}
	mark := h.auditMark()
	u, created, err := h.srv.Ops().OIDCSignIn(h.ctx, oidcIdentity("sub-erin", "erin"))
	require.ErrorIs(t, err, ErrNoFreeUsername)
	require.ErrorIs(t, err, store.ErrConflict)
	assert.NotErrorIs(t, err, ErrUserDisabled)
	assert.Nil(t, u)
	assert.False(t, created)
	assert.Empty(t, h.auditSince(mark))
	assert.NotContains(t, err.Error(), "sub-erin")
	require.NoError(t, h.st.InTx(h.ctx, func(tx *store.Tx) error {
		_, err := tx.IdentityBySubject(h.ctx, testIssuer, "sub-erin")
		assert.ErrorIs(t, err, store.ErrNotFound, "nothing was created")
		return nil
	}))
}

// TestOIDCSignInConcurrentFirst races first sign-ins of one subject on real
// goroutines against the real store: each round must end with one user,
// one user.create, and every caller signed in as that user.
func TestOIDCSignInConcurrentFirst(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	const rounds, callers = 10, 2
	for r := range rounds {
		id := oidcIdentity(fmt.Sprintf("sub-race-%d", r), "racer")
		mark := h.auditMark()
		var (
			wg      sync.WaitGroup
			start   = make(chan struct{})
			users   [callers]*store.User
			creates [callers]bool
			errs    [callers]error
		)
		for i := range callers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				cp := *id
				users[i], creates[i], errs[i] = h.srv.Ops().OIDCSignIn(h.ctx, &cp)
			}()
		}
		close(start)
		wg.Wait()

		nCreated := 0
		for i := range callers {
			require.NoError(t, errs[i], "round %d caller %d", r, i)
			require.NotNil(t, users[i])
			assert.Equal(t, users[0].ID, users[i].ID, "round %d: every caller gets the same user", r)
			if creates[i] {
				nCreated++
			}
		}
		assert.Equal(t, 1, nCreated, "round %d: exactly one caller created the user", r)
		assert.Len(t, userCreates(h, mark), 1, "round %d: exactly one user.create", r)
	}
	assert.Contains(t, h.metricsText(), fmt.Sprintf("whisper_oidc_users_created_total %d\n", rounds))
}

func TestOIDCSignInRequiredClaims(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	ops := h.srv.Ops()
	ops.OIDCRequire = []auth.ClaimRequirement{{Name: "groups", Value: "wn"}, {Name: "hd", Value: "corp.example"}}

	// Unlinked, a claim missing: refused, the failed claim named, nothing
	// created.
	id := oidcIdentity("sub-gate", "gina")
	mark := h.auditMark()
	u, created, err := ops.OIDCSignIn(h.ctx, id)
	var refused *SignInRefused
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, &SignInRefused{Outcome: obs.LoginOIDCClaim, Claim: "hd"}, refused)
	assert.NotErrorIs(t, err, ErrUserDisabled)
	assert.Nil(t, u)
	assert.False(t, created)
	assert.Empty(t, h.auditSince(mark))
	_, err = h.st.UserByUsername(h.ctx, "gina")
	assert.ErrorIs(t, err, store.ErrNotFound)

	// All claims hold: created.
	id.Claims["hd"] = "corp.example"
	u, created, err = ops.OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	require.True(t, created)
	before, err := h.st.IdentityByUser(h.ctx, u.ID)
	require.NoError(t, err)

	// Linked, a claim missing: refused naming the user, identity untouched.
	h.clk.Advance(time.Hour)
	again := *id
	again.Claims = map[string]any{"hd": "corp.example", "groups": []any{"other"}}
	again.Email = "changed@corp.example"
	_, _, err = ops.OIDCSignIn(h.ctx, &again)
	require.ErrorAs(t, err, &refused)
	assert.Equal(t, &SignInRefused{Outcome: obs.LoginOIDCClaim, Username: "gina", Claim: "groups"}, refused)
	after, err := h.st.IdentityByUser(h.ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, before, after, "a refused sign-in changes nothing")

	// No requirements admit everyone (--oidc-allow-any-user).
	ops.OIDCRequire = nil
	_, _, err = ops.OIDCSignIn(h.ctx, &oidc.Identity{Issuer: testIssuer, Subject: "sub-any"})
	require.NoError(t, err)
}

// oidcServer is a server on h's store with single sign-on against idp,
// started (discovery running) and ready.
func oidcServer(t *testing.T, h *harness, idp *oidctest.Fake) *Server {
	t.Helper()
	srv, _, _ := newServerOn(t, h, func(c *Config) {
		c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCAllowAnyUser = "https://wn.example", idp.URL(), "wn", true
	})
	require.NoError(t, srv.Start(h.ctx))
	require.Eventually(t, srv.OIDC().Ready, 5*time.Second, 10*time.Millisecond)
	return srv
}

func TestOIDCAttemptLifecycle(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	idp := oidctest.New(t)
	idp.SetClaims(map[string]any{"preferred_username": "olga"})

	_, _, err := h.srv.BeginOIDC(h.ctx, "/ui/")
	assert.ErrorIs(t, err, ErrOIDCNotConfigured)
	_, err = h.srv.TakeOIDCAttempt(h.ctx, "x", "y")
	assert.ErrorIs(t, err, ErrOIDCNotConfigured)

	srv := oidcServer(t, h, idp)
	cookie, authURL, err := srv.BeginOIDC(h.ctx, "/ui/queues")
	require.NoError(t, err)
	require.NotEmpty(t, cookie)
	code, state := idp.Authorize(authURL)

	for name, args := range map[string][2]string{
		"no cookie":      {"", state},
		"unknown cookie": {"not-an-attempt", state},
	} {
		_, err := srv.TakeOIDCAttempt(h.ctx, args[0], args[1])
		assert.ErrorIs(t, err, ErrNoOIDCAttempt, name)
	}
	a, err := srv.TakeOIDCAttempt(h.ctx, cookie, state)
	require.NoError(t, err)
	assert.Equal(t, "/ui/queues", a.Next)
	_, err = srv.TakeOIDCAttempt(h.ctx, cookie, state)
	assert.ErrorIs(t, err, ErrNoOIDCAttempt, "single use")

	u, created, err := srv.FinishOIDC(h.ctx, a, code)
	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, "olga", u.Username)

	// A wrong state uses the attempt up.
	cookie, _, err = srv.BeginOIDC(h.ctx, "/ui/")
	require.NoError(t, err)
	_, err = srv.TakeOIDCAttempt(h.ctx, cookie, "forged")
	assert.ErrorIs(t, err, ErrNoOIDCAttempt)
	ok, err := h.st.OIDCLoginExists(h.ctx, auth.HashToken(cookie))
	require.NoError(t, err)
	assert.False(t, ok, "consumed")

	// Expired.
	cookie, authURL, err = srv.BeginOIDC(h.ctx, "/ui/")
	require.NoError(t, err)
	_, state = idp.Authorize(authURL)
	h.clk.Advance(OIDCAttemptTTL)
	_, err = srv.TakeOIDCAttempt(h.ctx, cookie, state)
	assert.ErrorIs(t, err, ErrNoOIDCAttempt)
}

// TestTakeOIDCAttemptUnknownSkipsWriter: a callback whose cookie names no
// attempt is answered from the reader pool, never waiting for the writer.
func TestTakeOIDCAttemptUnknownSkipsWriter(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	srv := oidcServer(t, h, oidctest.New(t))
	held, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- h.st.InTx(h.ctx, func(*store.Tx) error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	ctx, cancel := context.WithTimeout(h.ctx, 2*time.Second)
	defer cancel()
	_, err := srv.TakeOIDCAttempt(ctx, "not-an-attempt", "state")
	close(release)
	assert.ErrorIs(t, err, ErrNoOIDCAttempt, "answered while the writer is held")
	require.NoError(t, <-done)
}

func TestBeginOIDCBeforeDiscovery(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	idp := oidctest.New(t)
	srv, _, _ := newServerOn(t, h, func(c *Config) {
		c.PublicURL, c.OIDCIssuer, c.OIDCClientID, c.OIDCAllowAnyUser = "https://wn.example", idp.URL(), "wn", true
	})
	require.True(t, srv.OIDCEnabled())
	_, _, err := srv.BeginOIDC(h.ctx, "/ui/")
	assert.ErrorIs(t, err, oidc.ErrUnavailable, "discovery starts with Start")
}

// TestOIDCSignInUnverifiedEmailNoUsername: an unverified email never names
// the account, so nobody can squat a username from someone else's address.
func TestOIDCSignInUnverifiedEmailNoUsername(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := &oidc.Identity{Issuer: testIssuer, Subject: "sub-squat", Email: "victim@corp.example"}
	u, created, err := h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	require.True(t, created)
	assert.True(t, strings.HasPrefix(u.Username, "oidc-"), u.Username)

	id = &oidc.Identity{Issuer: testIssuer, Subject: "sub-victim", Email: "victim@corp.example", EmailVerified: true}
	u, _, err = h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)
	assert.Equal(t, "victim", u.Username, "a verified email may name the account")
}

// TestOIDCSignInCorruptLink: an identity whose user row is gone (possible
// only with foreign keys off, e.g. a hand-edited database) is an error,
// never a reason to create another account.
func TestOIDCSignInCorruptLink(t *testing.T) {
	t.Parallel()
	h := newHarness(t)
	id := oidcIdentity("sub-ghost", "ghost")
	u, _, err := h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.NoError(t, err)

	raw, err := sql.Open("sqlite", "file:"+filepath.Join(h.dir, "wn.db")+"?_pragma=foreign_keys(0)&_pragma=busy_timeout(5000)")
	require.NoError(t, err)
	defer raw.Close()
	_, err = raw.ExecContext(h.ctx, `DELETE FROM users WHERE id = ?`, u.ID)
	require.NoError(t, err)

	mark := h.auditMark()
	got, created, err := h.srv.Ops().OIDCSignIn(h.ctx, id)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "linked to missing user")
	assert.NotContains(t, err.Error(), "sub-ghost")
	assert.Nil(t, got)
	assert.False(t, created)
	assert.Empty(t, userCreates(h, mark), "no user.create")
	_, err = h.st.UserByUsername(h.ctx, "ghost-2")
	assert.ErrorIs(t, err, store.ErrNotFound, "no new user")
	_, err = h.st.UserByUsername(h.ctx, "ghost")
	assert.ErrorIs(t, err, store.ErrNotFound)
}
