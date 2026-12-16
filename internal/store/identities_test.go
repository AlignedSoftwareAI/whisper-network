package store

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/deweysasser/whisper-network/internal/api"
)

func ssoUser(t *testing.T, f *fixture, name, subject string) *User {
	t.Helper()
	var u *User
	require.NoError(t, f.s.InTx(f.ctx, func(tx *Tx) error {
		var err error
		u, err = tx.CreateSSOUser(f.ctx, name, Identity{Issuer: "https://idp", Subject: subject, Email: name + "@example.com", Name: "N " + name})
		return err
	}))
	return u
}

func TestCreateSSOUser(t *testing.T) {
	f := newFixture(t)
	u := ssoUser(t, f, "alice", "sub-1")

	got, err := f.s.UserByUsername(f.ctx, "alice")
	require.NoError(t, err)
	require.Equal(t, u.ID, got.ID)
	require.Empty(t, got.PasswordHash)
	require.False(t, got.MustChangePassword)

	require.NoError(t, f.s.InTx(f.ctx, func(tx *Tx) error {
		id, err := tx.IdentityBySubject(f.ctx, "https://idp", "sub-1")
		require.NoError(t, err)
		require.Equal(t, u.ID, id.UserID)
		require.Equal(t, "alice@example.com", id.Email)
		require.Equal(t, "N alice", id.Name)
		require.Nil(t, id.LastLoginAt)
		_, err = tx.IdentityBySubject(f.ctx, "https://idp", "nope")
		require.ErrorIs(t, err, ErrNotFound)
		return nil
	}))

	byUser, err := f.s.IdentityByUser(f.ctx, u.ID)
	require.NoError(t, err)
	require.Equal(t, "sub-1", byUser.Subject)
	admin, err := f.s.UserByUsername(f.ctx, "admin")
	require.NoError(t, err)
	_, err = f.s.IdentityByUser(f.ctx, admin.ID)
	require.ErrorIs(t, err, ErrNotFound)

	all, err := f.s.IdentitiesByUser(f.ctx)
	require.NoError(t, err)
	require.Len(t, all, 1)
	require.Equal(t, "sub-1", all[u.ID].Subject)
}

func TestTouchIdentity(t *testing.T) {
	f := newFixture(t)
	u := ssoUser(t, f, "alice", "sub-1")
	at := f.clk.Now().Add(time.Hour)
	require.NoError(t, f.s.InTx(f.ctx, func(tx *Tx) error {
		require.NoError(t, tx.TouchIdentity(f.ctx, "https://idp", "sub-1", "", "New", at))
		require.ErrorIs(t, tx.TouchIdentity(f.ctx, "https://idp", "other", "", "", at), ErrNotFound)
		return nil
	}))
	id, err := f.s.IdentityByUser(f.ctx, u.ID)
	require.NoError(t, err)
	require.Empty(t, id.Email)
	require.Equal(t, "New", id.Name)
	require.NotNil(t, id.LastLoginAt)
	require.True(t, id.LastLoginAt.Equal(at))
}

func TestCreateSSOUserConflicts(t *testing.T) {
	f := newFixture(t)
	ssoUser(t, f, "alice", "sub-1")

	err := f.s.InTx(f.ctx, func(tx *Tx) error {
		_, err := tx.CreateSSOUser(f.ctx, "alice", Identity{Issuer: "https://idp", Subject: "sub-2"})
		return err
	})
	require.ErrorIs(t, err, ErrConflict)
	require.NotErrorIs(t, err, ErrIdentityExists)

	err = f.s.InTx(f.ctx, func(tx *Tx) error {
		_, err := tx.CreateSSOUser(f.ctx, "bob", Identity{Issuer: "https://idp", Subject: "sub-1"})
		return err
	})
	require.ErrorIs(t, err, ErrIdentityExists)
	require.ErrorIs(t, err, ErrConflict)

	_, err = f.s.UserByUsername(f.ctx, "bob")
	require.ErrorIs(t, err, ErrNotFound, "no orphan user row")
	_, err = f.s.UserByUsername(f.ctx, "alice")
	require.NoError(t, err)

	// Even if the caller swallows the error and commits, nothing is left over.
	require.NoError(t, f.s.InTx(f.ctx, func(tx *Tx) error {
		_, err := tx.CreateSSOUser(f.ctx, "carol", Identity{Issuer: "https://idp", Subject: "sub-1"})
		require.ErrorIs(t, err, ErrIdentityExists)
		return nil
	}))
	_, err = f.s.UserByUsername(f.ctx, "carol")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestUsernameBySubject(t *testing.T) {
	f := newFixture(t)
	ssoUser(t, f, "alice", "sub-1")
	name, err := f.s.UsernameBySubject(f.ctx, "https://idp", "sub-1")
	require.NoError(t, err)
	require.Equal(t, "alice", name)
	_, err = f.s.UsernameBySubject(f.ctx, "https://idp", "sub-2")
	require.ErrorIs(t, err, ErrNotFound)
	_, err = f.s.UsernameBySubject(f.ctx, "https://other-idp", "sub-1")
	require.ErrorIs(t, err, ErrNotFound, "matched by issuer and subject together")
}

func TestOIDCLoginExists(t *testing.T) {
	f := newFixture(t)
	ok, err := f.s.OIDCLoginExists(f.ctx, "h1")
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, f.s.CreateOIDCLogin(f.ctx, OIDCLogin{ID: "h1", State: "s", Nonce: "n", Verifier: "v",
		ExpiresAt: f.clk.Now().Add(-time.Minute)}))
	ok, err = f.s.OIDCLoginExists(f.ctx, "h1")
	require.NoError(t, err)
	require.True(t, ok, "expired rows exist until taken or reaped")
	_, err = f.s.TakeOIDCLogin(f.ctx, "h1")
	require.NoError(t, err)
	ok, err = f.s.OIDCLoginExists(f.ctx, "h1")
	require.NoError(t, err)
	require.False(t, ok)
}

func TestCreateUserStillRefusesEmptyHash(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.CreateUser(f.ctx, "x", "", false)
	require.ErrorIs(t, err, ErrInvalid)
}

func TestTakeOIDCLoginSingleUse(t *testing.T) {
	f := newFixture(t)
	exp := f.clk.Now().Add(-time.Minute) // expired rows are still returned
	require.NoError(t, f.s.CreateOIDCLogin(f.ctx, OIDCLogin{ID: "h1", State: "s", Nonce: "n", Verifier: "v", Next: "/ui/", ExpiresAt: exp}))
	require.ErrorIs(t, f.s.CreateOIDCLogin(f.ctx, OIDCLogin{ID: "h1", State: "s", Nonce: "n", Verifier: "v"}), ErrConflict)

	l, err := f.s.TakeOIDCLogin(f.ctx, "h1")
	require.NoError(t, err)
	require.Equal(t, "s", l.State)
	require.Equal(t, "n", l.Nonce)
	require.Equal(t, "v", l.Verifier)
	require.Equal(t, "/ui/", l.Next)
	require.True(t, l.ExpiresAt.Equal(exp))

	_, err = f.s.TakeOIDCLogin(f.ctx, "h1")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestDeleteExpiredOIDCLogins(t *testing.T) {
	f := newFixture(t)
	now := f.clk.Now()
	require.NoError(t, f.s.CreateOIDCLogin(f.ctx, OIDCLogin{ID: "old", State: "s", Nonce: "n", Verifier: "v", ExpiresAt: now.Add(-time.Second)}))
	require.NoError(t, f.s.CreateOIDCLogin(f.ctx, OIDCLogin{ID: "live", State: "s", Nonce: "n", Verifier: "v", ExpiresAt: now.Add(time.Minute)}))

	n, err := f.s.DeleteExpiredOIDCLogins(f.ctx, now)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	_, err = f.s.TakeOIDCLogin(f.ctx, "live")
	require.NoError(t, err)
	_, err = f.s.TakeOIDCLogin(f.ctx, "old")
	require.ErrorIs(t, err, ErrNotFound)
}

func TestEnableUser(t *testing.T) {
	f := newFixture(t)
	u, err := f.s.CreateUser(f.ctx, "bob", "hash", false)
	require.NoError(t, err)
	require.NoError(t, f.s.DisableUser(f.ctx, u.ID))
	got, err := f.s.UserByID(f.ctx, u.ID)
	require.NoError(t, err)
	require.NotNil(t, got.DisabledAt)

	require.NoError(t, f.s.InTx(f.ctx, func(tx *Tx) error { return tx.EnableUser(f.ctx, u.ID) }))
	got, err = f.s.UserByID(f.ctx, u.ID)
	require.NoError(t, err)
	require.Nil(t, got.DisabledAt)

	err = f.s.InTx(f.ctx, func(tx *Tx) error { return tx.EnableUser(f.ctx, 9999) })
	require.ErrorIs(t, err, ErrNotFound)
}

func TestCountUsersAndHasSSOAdmin(t *testing.T) {
	f := newFixture(t)
	_, err := f.s.CreateUser(f.ctx, "pw", "hash", false)
	require.NoError(t, err)
	active := ssoUser(t, f, "active", "sub-a")
	off := ssoUser(t, f, "off", "sub-b")
	require.NoError(t, f.s.AddGrant(f.ctx, off.Principal(), api.RoleAdmin, "*", "test"))
	require.NoError(t, f.s.DisableUser(f.ctx, off.ID))

	c, err := f.s.CountUsers(f.ctx)
	require.NoError(t, err)
	require.Equal(t, map[[2]string]int{
		{"password", "active"}: 2, {"password", "disabled"}: 0,
		{"oidc", "active"}: 1, {"oidc", "disabled"}: 1,
	}, c)

	// The bootstrap admin is a password user; a disabled SSO admin does not count.
	ok, err := f.s.HasSSOAdmin(f.ctx, "https://idp")
	require.NoError(t, err)
	require.False(t, ok)

	// A non-admin grant does not count either.
	require.NoError(t, f.s.AddGrant(f.ctx, active.Principal(), api.RoleSubmit, "*", "test"))
	ok, err = f.s.HasSSOAdmin(f.ctx, "https://idp")
	require.NoError(t, err)
	require.False(t, ok)

	require.NoError(t, f.s.AddGrant(f.ctx, active.Principal(), api.RoleAdmin, "*", "test"))
	ok, err = f.s.HasSSOAdmin(f.ctx, "https://idp")
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = f.s.HasSSOAdmin(f.ctx, "https://another-idp")
	require.NoError(t, err)
	require.False(t, ok, "an admin linked to another issuer cannot sign in")
}
