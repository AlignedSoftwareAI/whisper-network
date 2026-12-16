package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/deweysasser/whisper-network/internal/api"
)

// ErrIdentityExists is returned (wrapping ErrConflict) by CreateSSOUser when
// the (issuer, subject) pair is already linked to a user.
var ErrIdentityExists = errors.New("store: identity already linked")

// Identity links an IdP (issuer, subject) to a user. Email and Name are the
// latest values from the IdP and are for display to administrators only.
//
// Invariant: a user has an identity row if and only if its password_hash is
// empty. CreateSSOUser creates both together; nothing links an identity to
// an existing user today. Any future link (or relink) must, in the same
// transaction, blank the user's password hash and end its sessions, so no
// account ever has two ways in.
type Identity struct {
	Issuer, Subject string
	UserID          int64
	Email, Name     string
	CreatedAt       time.Time
	LastLoginAt     *time.Time
}

const identityCols = `issuer, subject, user_id, email, name, created_at, last_login_at`

func scanIdentity(row interface{ Scan(...any) error }) (*Identity, error) {
	var id Identity
	var email, name sql.NullString
	var created int64
	var last sql.NullInt64
	if err := row.Scan(&id.Issuer, &id.Subject, &id.UserID, &email, &name, &created, &last); err != nil {
		return nil, err
	}
	id.Email, id.Name = email.String, name.String
	id.CreatedAt = fromMS(created)
	id.LastLoginAt = optTime(last)
	return &id, nil
}

func nullStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// IdentityBySubject returns the identity for (issuer, subject), or
// ErrNotFound.
func (t *Tx) IdentityBySubject(ctx context.Context, issuer, subject string) (*Identity, error) {
	id, err := scanIdentity(t.tx.QueryRowContext(ctx,
		`SELECT `+identityCols+` FROM user_identities WHERE issuer = ? AND subject = ?`, issuer, subject))
	if err != nil {
		return nil, notFound(err, "identity")
	}
	return id, nil
}

// IdentityByUser returns the identity linked to a user, or ErrNotFound when
// the user has none (a password user).
func (s *Store) IdentityByUser(ctx context.Context, userID int64) (*Identity, error) {
	id, err := scanIdentity(s.r.QueryRowContext(ctx,
		`SELECT `+identityCols+` FROM user_identities WHERE user_id = ?`, userID))
	if err != nil {
		return nil, notFound(err, fmt.Sprintf("identity for user %d", userID))
	}
	return id, nil
}

// CreateSSOUser creates a passwordless user (password_hash ”,
// must_change_password 0) and links id to it, atomically. id.UserID and
// id.CreatedAt are ignored. ErrConflict if the username is taken; if the
// (issuer, subject) is already linked the error also satisfies
// errors.Is(err, ErrIdentityExists).
func (t *Tx) CreateSSOUser(ctx context.Context, username string, id Identity) (*User, error) {
	if username == "" || id.Issuer == "" || id.Subject == "" {
		return nil, fmt.Errorf("%w: username, issuer and subject are required", ErrInvalid)
	}
	now := fromMS(toMS(t.s.now()))
	// Savepoint so a failed insert leaves nothing behind even if the caller
	// swallows the error and keeps using the transaction.
	if _, err := t.tx.ExecContext(ctx, `SAVEPOINT sso_user`); err != nil {
		return nil, fmt.Errorf("create sso user %q: %w", username, err)
	}
	u, err := t.createSSOUser(ctx, username, id, now)
	if err != nil {
		if _, rerr := t.tx.ExecContext(ctx, `ROLLBACK TO sso_user`); rerr != nil {
			return nil, errors.Join(err, rerr)
		}
		_, _ = t.tx.ExecContext(ctx, `RELEASE sso_user`)
		return nil, err
	}
	if _, err := t.tx.ExecContext(ctx, `RELEASE sso_user`); err != nil {
		return nil, fmt.Errorf("create sso user %q: %w", username, err)
	}
	return u, nil
}

func (t *Tx) createSSOUser(ctx context.Context, username string, id Identity, now time.Time) (*User, error) {
	res, err := t.tx.ExecContext(ctx,
		`INSERT INTO users (username, password_hash, must_change_password, created_at) VALUES (?, '', 0, ?)`,
		username, toMS(now))
	if isUnique(err) {
		return nil, fmt.Errorf("create sso user %q: %w", username, ErrConflict)
	}
	if err != nil {
		return nil, fmt.Errorf("create sso user %q: %w", username, err)
	}
	uid, err := res.LastInsertId()
	if err != nil {
		return nil, fmt.Errorf("create sso user %q: %w", username, err)
	}
	_, err = t.tx.ExecContext(ctx,
		`INSERT INTO user_identities (issuer, subject, user_id, email, name, created_at) VALUES (?,?,?,?,?,?)`,
		id.Issuer, id.Subject, uid, nullStr(id.Email), nullStr(id.Name), toMS(now))
	if isUnique(err) {
		return nil, fmt.Errorf("create sso user %q: %w: %w", username, ErrIdentityExists, ErrConflict)
	}
	if err != nil {
		return nil, fmt.Errorf("create sso user %q: %w", username, err)
	}
	return &User{ID: uid, Username: username, CreatedAt: now}, nil
}

// TouchIdentity records a sign-in: sets last_login_at to at and refreshes
// email and name (empty means NULL). ErrNotFound if the identity is unknown.
func (t *Tx) TouchIdentity(ctx context.Context, issuer, subject, email, name string, at time.Time) error {
	res, err := t.tx.ExecContext(ctx,
		`UPDATE user_identities SET email = ?, name = ?, last_login_at = ? WHERE issuer = ? AND subject = ?`,
		nullStr(email), nullStr(name), toMS(at), issuer, subject)
	return mustAffect(res, err, "touch identity")
}

// IdentitiesByUser returns every identity keyed by user id.
func (s *Store) IdentitiesByUser(ctx context.Context) (map[int64]Identity, error) {
	rows, err := s.r.QueryContext(ctx, `SELECT `+identityCols+` FROM user_identities`)
	if err != nil {
		return nil, fmt.Errorf("list identities: %w", err)
	}
	defer rows.Close()
	out := map[int64]Identity{}
	for rows.Next() {
		id, err := scanIdentity(rows)
		if err != nil {
			return nil, fmt.Errorf("list identities: %w", err)
		}
		out[id.UserID] = *id
	}
	return out, rows.Err()
}

// UsernameBySubject returns the username linked to (issuer, subject), on
// the reader pool, or ErrNotFound when the identity is not linked.
func (s *Store) UsernameBySubject(ctx context.Context, issuer, subject string) (string, error) {
	var name string
	err := s.r.QueryRowContext(ctx, `
		SELECT u.username FROM user_identities i JOIN users u ON u.id = i.user_id
		WHERE i.issuer = ? AND i.subject = ?`, issuer, subject).Scan(&name)
	if err != nil {
		return "", notFound(err, "identity")
	}
	return name, nil
}

// HasSSOAdmin reports whether a non-disabled user linked to an identity of
// issuer holds admin on '*'. Users linked to another issuer cannot sign in
// while issuer is the configured one, so they do not count.
func (s *Store) HasSSOAdmin(ctx context.Context, issuer string) (bool, error) {
	var one int
	err := s.r.QueryRowContext(ctx, `
		SELECT 1 FROM grants g
		JOIN users u ON g.principal = 'user:' || u.id
		JOIN user_identities i ON i.user_id = u.id
		WHERE g.role = ? AND g.scope = '*' AND u.disabled_at IS NULL AND i.issuer = ? LIMIT 1`,
		string(api.RoleAdmin), issuer).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("has sso admin: %w", err)
	}
	return true, nil
}

// CountUsers counts users by sign-in method ("password" or "oidc") and
// state ("active" or "disabled"). All four keys are always present.
func (s *Store) CountUsers(ctx context.Context) (map[[2]string]int, error) {
	out := map[[2]string]int{
		{"password", "active"}: 0, {"password", "disabled"}: 0,
		{"oidc", "active"}: 0, {"oidc", "disabled"}: 0,
	}
	rows, err := s.r.QueryContext(ctx, `
		SELECT i.user_id IS NOT NULL, u.disabled_at IS NOT NULL, COUNT(*)
		FROM users u LEFT JOIN user_identities i ON i.user_id = u.id GROUP BY 1, 2`)
	if err != nil {
		return nil, fmt.Errorf("count users: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var sso, disabled bool
		var n int
		if err := rows.Scan(&sso, &disabled, &n); err != nil {
			return nil, fmt.Errorf("count users: %w", err)
		}
		method, state := "password", "active"
		if sso {
			method = "oidc"
		}
		if disabled {
			state = "disabled"
		}
		out[[2]string{method, state}] = n
	}
	return out, rows.Err()
}

// OIDCLogin is the server-side state of an in-flight OIDC sign-in. ID is the
// sha256 of the wn_oidc cookie value.
type OIDCLogin struct {
	ID, State, Nonce, Verifier, Next string
	ExpiresAt                        time.Time
}

// CreateOIDCLogin stores login state. ErrConflict if the id exists.
func (s *Store) CreateOIDCLogin(ctx context.Context, l OIDCLogin) error {
	if l.ID == "" || l.State == "" || l.Nonce == "" || l.Verifier == "" {
		return fmt.Errorf("%w: oidc login id, state, nonce and verifier are required", ErrInvalid)
	}
	return s.InTx(ctx, func(tx *Tx) error {
		_, err := tx.tx.ExecContext(ctx,
			`INSERT INTO oidc_logins (id, state, nonce, verifier, next, expires_at) VALUES (?,?,?,?,?,?)`,
			l.ID, l.State, l.Nonce, l.Verifier, l.Next, toMS(l.ExpiresAt))
		if isUnique(err) {
			return fmt.Errorf("create oidc login: %w", ErrConflict)
		}
		if err != nil {
			return fmt.Errorf("create oidc login: %w", err)
		}
		return nil
	})
}

// OIDCLoginExists reports, on the reader pool, whether login state id
// exists (expired or not). The callback checks it before TakeOIDCLogin so
// a request with an unknown or no attempt never takes the write lock.
func (s *Store) OIDCLoginExists(ctx context.Context, id string) (bool, error) {
	var one int
	err := s.r.QueryRowContext(ctx, `SELECT 1 FROM oidc_logins WHERE id = ?`, id).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("oidc login exists: %w", err)
	}
	return true, nil
}

// TakeOIDCLogin returns and deletes the login state, atomically (single
// use). ErrNotFound if absent. Expired rows are returned too; the caller
// checks ExpiresAt.
func (s *Store) TakeOIDCLogin(ctx context.Context, id string) (*OIDCLogin, error) {
	return inTx1(ctx, s, func(tx *Tx) (*OIDCLogin, error) {
		var l OIDCLogin
		var exp int64
		err := tx.tx.QueryRowContext(ctx,
			`SELECT id, state, nonce, verifier, next, expires_at FROM oidc_logins WHERE id = ?`, id).
			Scan(&l.ID, &l.State, &l.Nonce, &l.Verifier, &l.Next, &exp)
		if err != nil {
			return nil, notFound(err, "oidc login")
		}
		l.ExpiresAt = fromMS(exp)
		res, err := tx.tx.ExecContext(ctx, `DELETE FROM oidc_logins WHERE id = ?`, id)
		if err := mustAffect(res, err, "take oidc login"); err != nil {
			return nil, err
		}
		return &l, nil
	})
}

// DeleteExpiredOIDCLogins deletes login state that expired at or before now
// and returns how many.
func (s *Store) DeleteExpiredOIDCLogins(ctx context.Context, now time.Time) (int64, error) {
	return inTx1(ctx, s, func(tx *Tx) (int64, error) {
		res, err := tx.tx.ExecContext(ctx, `DELETE FROM oidc_logins WHERE expires_at <= ?`, toMS(now))
		if err != nil {
			return 0, fmt.Errorf("delete expired oidc logins: %w", err)
		}
		return res.RowsAffected()
	})
}
