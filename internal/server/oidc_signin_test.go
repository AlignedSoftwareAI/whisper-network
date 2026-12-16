package server

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/deweysasser/whisper-network/internal/api"
	"github.com/deweysasser/whisper-network/internal/auth/oidc"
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
	assert.Contains(t, m, "whisper_oidc_users_created_total 1")
	assert.Contains(t, m, `whisper_users{method="oidc",state="active"} 1`)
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
	assert.Contains(t, h.metricsText(), "whisper_oidc_users_created_total 1")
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
	assert.Contains(t, h.metricsText(), fmt.Sprintf("whisper_oidc_users_created_total %d", rounds))
}
