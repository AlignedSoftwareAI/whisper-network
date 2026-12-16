package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/deweysasser/whisper-network/internal/auth"
	"github.com/deweysasser/whisper-network/internal/auth/oidc"
	"github.com/deweysasser/whisper-network/internal/store"
)

// ErrUserDisabled is returned by OIDCSignIn when the identity is linked to
// a disabled user. Only an administrator's user.enable revives the user.
var ErrUserDisabled = errors.New("user is disabled")

// oidcUsernameAttempts bounds the username candidates a first sign-in
// tries: base, base-2, ... base-20.
const oidcUsernameAttempts = 20

// errAlreadyLinked aborts a create attempt that finds the identity linked
// (another sign-in of the same subject won the race).
var errAlreadyLinked = errors.New("identity already linked")

// OIDCSignIn finds or creates the user for a verified OIDC identity. It
// does not start a session: the caller does, with StartSession and
// LoginInfo{Method: MethodOIDC, NewUser: created}.
//
// Accounts are found only by (issuer, subject), never by username or
// email. A linked user has its identity's last_login_at, email and name
// refreshed, unless disabled: then nothing changes and the error is
// ErrUserDisabled. An unlinked identity gets a new passwordless user with
// no grants, named from the identity's claims (auth.DeriveUsername) and
// suffixed -2, -3, ... when taken; it is audited as user.create by the new
// user with details {"via":"oidc","issuer":...}. The email is stored only
// when the IdP says it is verified.
//
// Concurrent first sign-ins of one subject end with one user: each create
// attempt re-checks the link inside its transaction, and a loser signs in
// as the winner's user with created false.
func (o *Ops) OIDCSignIn(ctx context.Context, id *oidc.Identity) (*store.User, bool, error) {
	if id == nil || id.Issuer == "" || id.Subject == "" {
		return nil, false, fmt.Errorf("%w: oidc identity needs an issuer and a subject", store.ErrInvalid)
	}
	switch u, err := o.oidcLinked(ctx, id); {
	case err == nil:
		return u, false, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, false, err
	}

	base := auth.DeriveUsername(id.PreferredUsername, id.Email, id.Subject)
	for n := 1; n <= oidcUsernameAttempts; n++ {
		u, err := o.oidcCreate(ctx, id, auth.UsernameCandidate(base, n))
		switch {
		case err == nil:
			if o.OIDCUserCreated != nil {
				o.OIDCUserCreated()
			}
			o.usersChanged(ctx)
			return u, true, nil
		case errors.Is(err, errAlreadyLinked), errors.Is(err, store.ErrIdentityExists):
			// ErrIdentityExists wraps ErrConflict, so it is checked first.
			// It is defensive: unreachable while write transactions
			// serialize (BEGIN IMMEDIATE) and oidcCreate re-checks the link
			// inside its transaction, which yields errAlreadyLinked instead.
			u, err := o.oidcLinked(ctx, id)
			if err != nil {
				return nil, false, err
			}
			return u, false, nil
		case errors.Is(err, store.ErrConflict):
			continue // username taken: next candidate
		default:
			return nil, false, err
		}
	}
	// The base is derived from claims, so it is left out of the error.
	return nil, false, fmt.Errorf("%w: no free username after %d candidates for a new single sign-on user",
		store.ErrConflict, oidcUsernameAttempts)
}

// oidcLinked returns the user linked to id and records the sign-in on the
// identity. ErrNotFound if the identity is not linked; ErrUserDisabled,
// with nothing recorded, if the user is disabled.
func (o *Ops) oidcLinked(ctx context.Context, id *oidc.Identity) (*store.User, error) {
	var u *store.User
	err := o.Store.InTx(ctx, func(tx *store.Tx) error {
		ident, err := tx.IdentityBySubject(ctx, id.Issuer, id.Subject)
		if err != nil {
			return err
		}
		// The writer connection serializes transactions, so the user row
		// read on the reader pool cannot change before the touch below
		// commits; a disable that lands after it is caught when the
		// session starts (CreateSession confirms the user is enabled).
		if u, err = o.Store.UserByID(ctx, ident.UserID); err != nil {
			if errors.Is(err, store.ErrNotFound) {
				// A linked identity without its user is corruption, not
				// "not linked": never fall through to creating another.
				return fmt.Errorf("oidc sign-in: identity is linked to missing user %d", ident.UserID)
			}
			return fmt.Errorf("oidc sign-in: load linked user %d: %w", ident.UserID, err)
		}
		if u.DisabledAt != nil {
			return ErrUserDisabled
		}
		return tx.TouchIdentity(ctx, id.Issuer, id.Subject, verifiedEmail(id), id.Name, o.now())
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

// oidcCreate makes one attempt to create the user username linked to id,
// audited as user.create by that user. errAlreadyLinked if id is linked
// by now; ErrConflict if username is taken.
func (o *Ops) oidcCreate(ctx context.Context, id *oidc.Identity, username string) (*store.User, error) {
	var u *store.User
	target := "user:" + username
	// The actor is the user being created. Grant (granted_by) is unused:
	// a new SSO user gets no grants.
	a := Actor{Name: target}
	err := o.change(ctx, a, func(tx *store.Tx, rec recorder) error {
		switch _, err := tx.IdentityBySubject(ctx, id.Issuer, id.Subject); {
		case err == nil:
			return errAlreadyLinked
		case !errors.Is(err, store.ErrNotFound):
			return err
		}
		var err error
		u, err = tx.CreateSSOUser(ctx, username, store.Identity{Issuer: id.Issuer, Subject: id.Subject,
			Email: verifiedEmail(id), Name: id.Name})
		if err != nil {
			return err
		}
		if err := tx.TouchIdentity(ctx, id.Issuer, id.Subject, verifiedEmail(id), id.Name, o.now()); err != nil {
			return err
		}
		return rec("user.create", target, map[string]any{"via": "oidc", "issuer": id.Issuer})
	})
	if err != nil {
		return nil, err
	}
	return u, nil
}

// verifiedEmail is the identity's email if the IdP verified it, else "".
func verifiedEmail(id *oidc.Identity) string {
	if id.EmailVerified {
		return id.Email
	}
	return ""
}
