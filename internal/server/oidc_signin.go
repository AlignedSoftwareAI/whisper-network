package server

import (
	"context"
	"errors"
	"fmt"

	"github.com/deweysasser/whisper-network/internal/auth"
	"github.com/deweysasser/whisper-network/internal/auth/oidc"
	"github.com/deweysasser/whisper-network/internal/obs"
	"github.com/deweysasser/whisper-network/internal/store"
)

// ErrUserDisabled matches (errors.Is) the *SignInRefused that OIDCSignIn
// returns when the identity is linked to a disabled user. Only an
// administrator's user.enable revives the user.
var ErrUserDisabled = errors.New("user is disabled")

// ErrNoFreeUsername is returned (wrapped) by OIDCSignIn when every username
// candidate for a new single sign-on user is taken. It wraps
// store.ErrConflict. It is a server-side failure, not a refusal of the
// person.
var ErrNoFreeUsername = fmt.Errorf("%w: no free username for a new single sign-on user", store.ErrConflict)

// SignInRefused is OIDCSignIn's refusal of a verified identity: the person
// is authenticated but may not sign in. Nothing is written for a refusal.
type SignInRefused struct {
	// Outcome is obs.LoginOIDCClaim (a required claim is missing) or
	// obs.LoginDisabled (the linked user is disabled).
	Outcome string
	// Username is the linked user, set only when the identity is linked.
	Username string
	// Claim is, for obs.LoginOIDCClaim, the name (never the value) of the
	// first requirement that failed.
	Claim string
}

func (e *SignInRefused) Error() string {
	return "single sign-on refused: " + e.Outcome
}

// Is makes a disabled-user refusal match ErrUserDisabled.
func (e *SignInRefused) Is(target error) bool {
	return target == ErrUserDisabled && e.Outcome == obs.LoginDisabled
}

// oidcUsernameAttempts bounds the username candidates a first sign-in
// tries: base, base-2, ... base-20.
const oidcUsernameAttempts = 20

// errAlreadyLinked aborts a create attempt that finds the identity linked
// (another sign-in of the same subject won the race).
var errAlreadyLinked = errors.New("identity already linked")

// OIDCSignIn admits and finds or creates the user for a verified OIDC
// identity. It does not start a session: the caller does, with
// StartSession and LoginInfo{Method: MethodOIDC, NewUser: created}.
//
// First the identity's claims are checked against Ops.OIDCRequire (all
// must hold; none configured admits everyone): a miss is a
// *SignInRefused{Outcome: obs.LoginOIDCClaim} naming the linked user, if
// any, and the failed claim, and nothing is created or touched.
//
// Accounts are found only by (issuer, subject), never by username or
// email. A linked user has its identity's last_login_at, email and name
// refreshed, unless disabled: then nothing changes and the error is a
// *SignInRefused{Outcome: obs.LoginDisabled} (errors.Is ErrUserDisabled).
// An unlinked identity gets a new passwordless user with no grants, named
// from the identity's claims (auth.DeriveUsername; the email's local part
// only when the email is verified) and suffixed -2, -3, ... when taken; it
// is audited as user.create by the new user with details
// {"via":"oidc","issuer":...}. The email is stored only when the IdP says
// it is verified. No free username is ErrNoFreeUsername.
//
// Concurrent first sign-ins of one subject end with one user: each create
// attempt re-checks the link inside its transaction, and a loser signs in
// as the winner's user with created false.
func (o *Ops) OIDCSignIn(ctx context.Context, id *oidc.Identity) (*store.User, bool, error) {
	if id == nil || id.Issuer == "" || id.Subject == "" {
		return nil, false, fmt.Errorf("%w: oidc identity needs an issuer and a subject", store.ErrInvalid)
	}
	if failed, ok := auth.MatchClaims(id.Claims, o.OIDCRequire); !ok {
		return nil, false, &SignInRefused{Outcome: obs.LoginOIDCClaim, Username: o.linkedUsername(ctx, id), Claim: failed}
	}
	switch u, err := o.oidcLinked(ctx, id); {
	case err == nil:
		return u, false, nil
	case !errors.Is(err, store.ErrNotFound):
		return nil, false, err
	}

	// An unverified email could name the account after someone else's
	// address: only a verified one may supply the username.
	base := auth.DeriveUsername(id.PreferredUsername, verifiedEmail(id), id.Subject)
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
	return nil, false, fmt.Errorf("%w (%d candidates tried)", ErrNoFreeUsername, oidcUsernameAttempts)
}

// linkedUsername returns the username linked to id's (issuer, subject), or
// "" if none, so a refusal names the account only when one exists. A
// failed lookup is logged and treated as none: the refusal stands.
func (o *Ops) linkedUsername(ctx context.Context, id *oidc.Identity) string {
	name, err := o.Store.UsernameBySubject(ctx, id.Issuer, id.Subject)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		obs.Error(&o.Log, obs.EventAuthError).Err(err).Str(obs.FieldMethod, string(MethodOIDC)).
			Str(obs.FieldReason, ReasonUsernameLookup).Msg("looking up the account of a refused single sign-on")
	}
	return name
}

// oidcLinked returns the user linked to id and records the sign-in on the
// identity. ErrNotFound if the identity is not linked; a disabled
// *SignInRefused, with nothing recorded, if the user is disabled.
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
			return &SignInRefused{Outcome: obs.LoginDisabled, Username: u.Username}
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
