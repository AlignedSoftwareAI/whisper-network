package program

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/rs/zerolog"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zenizh/go-capturer"

	"github.com/deweysasser/whisper-network/internal/auth"
	"github.com/deweysasser/whisper-network/internal/auth/oidc"
	"github.com/deweysasser/whisper-network/internal/server"
	"github.com/deweysasser/whisper-network/internal/store"
)

// adminOps opens the data directory's store with audited operations, as
// the server would, for setting up state the CLI then acts on.
func adminOps(t *testing.T, data string) (*server.Ops, func()) {
	t.Helper()
	st, err := store.Open(context.Background(), store.Config{Path: server.DBPath(data)})
	require.NoError(t, err)
	return &server.Ops{Store: st, Log: zerolog.Nop(), PasswordParams: auth.DefaultPasswordParams()},
		func() { require.NoError(t, st.Close()) }
}

// runAdmin parses and runs one admin subcommand against data, returning
// its stdout, its stderr and its error.
func runAdmin(t *testing.T, data string, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	opts, perr := parse(t, append([]string{"admin"}, append(args, "--data", data)...)...)
	require.NoError(t, perr, args)
	ctx := context.Background()
	stderr = capturer.CaptureStderr(func() {
		stdout = capturer.CaptureStdout(func() {
			switch args[0] {
			case "create-user":
				err = opts.Admin.CreateUser.Run(ctx, zerolog.Nop())
			case "reset-password":
				err = opts.Admin.ResetPassword.Run(ctx, zerolog.Nop())
			case "enable-user":
				err = opts.Admin.EnableUser.Run(ctx, zerolog.Nop())
			default:
				t.Fatalf("runAdmin: unhandled %q", args[0])
			}
		})
	})
	return stdout, stderr, err
}

// TestAdminEnableUser: enable-user re-enables a disabled user, audited
// as user.enable by admin-cli.
func TestAdminEnableUser(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	ctx := context.Background()
	_, _, err := runAdmin(t, data, "create-user", "--username", "alice")
	require.NoError(t, err)

	ops, done := adminOps(t, data)
	require.NoError(t, ops.DisableUser(ctx, server.CLIActor(), "alice"))
	done()

	_, _, err = runAdmin(t, data, "enable-user", "--username", "alice")
	require.NoError(t, err)

	ops, done = adminOps(t, data)
	defer done()
	u, err := ops.Store.UserByUsername(ctx, "alice")
	require.NoError(t, err)
	assert.Nil(t, u.DisabledAt, "enabled again")
	audit, err := ops.Store.ListAudit(ctx, 0, 100)
	require.NoError(t, err)
	var enables []store.AuditEntry
	for _, e := range audit {
		if e.Action == "user.enable" {
			enables = append(enables, e)
		}
	}
	require.Len(t, enables, 1)
	assert.Equal(t, "admin-cli", enables[0].Actor)
	assert.Equal(t, "user:alice", enables[0].Target)

	_, _, err = runAdmin(t, data, "enable-user", "--username", "nobody")
	assert.ErrorIs(t, err, store.ErrNotFound)
}

// TestAdminResetPasswordSSOUser: reset-password refuses a user who signs
// in with SSO, so no account has two ways in.
func TestAdminResetPasswordSSOUser(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	ctx := context.Background()
	_, _, err := runAdmin(t, data, "create-user", "--username", "bootstrap") // creates the database
	require.NoError(t, err)
	ops, done := adminOps(t, data)
	u, created, err := ops.OIDCSignIn(ctx, &oidc.Identity{Issuer: "https://idp.example", Subject: "s-1",
		PreferredUsername: "sam"})
	require.NoError(t, err)
	require.True(t, created)
	require.Equal(t, "sam", u.Username)
	done()

	out, _, err := runAdmin(t, data, "reset-password", "--username", "sam")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "user signs in with SSO")
	assert.NotContains(t, out, "password", "no password is printed")
}

// TestAdminCreateUserPasswordLoginOff: create-user still works with
// password sign-in turned off, and says so.
func TestAdminCreateUserPasswordLoginOff(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data")
	const note = "note: password sign-in is turned off on this server"

	out, errOut, err := runAdmin(t, data, "create-user", "--username", "alice")
	require.NoError(t, err)
	assert.NotContains(t, out+errOut, note)

	out, errOut, err = runAdmin(t, data, "create-user", "--username", "bob", "--disable-password-login")
	require.NoError(t, err)
	assert.Contains(t, out, "user bob")
	assert.Contains(t, errOut, note)
	assert.NotContains(t, out, note, "stdout stays the user and password only")

	t.Setenv("WHISPER_DISABLE_PASSWORD_LOGIN", "true")
	_, errOut, err = runAdmin(t, data, "create-user", "--username", "carol")
	require.NoError(t, err)
	assert.Contains(t, errOut, note, "the server's environment variable is honoured")
}
