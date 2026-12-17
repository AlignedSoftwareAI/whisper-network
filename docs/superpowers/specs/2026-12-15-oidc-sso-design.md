# OIDC single sign-on for the UI

Issue: #115. Status: implemented. Reviewed by a builder check; its open questions are answered here. Updated after implementation to match what shipped (startup log, reaper count, `auth.login`, the password-off gate, audit bounding, `whisper_users` refresh).

## Intent

Let people sign in to the web UI (`/ui`) through an OpenID Connect identity
provider instead of a whisper-network password. API clients (`wnc_`) and
workers (`wnw_`) keep their bearer tokens unchanged.

## Goals

- "Sign in with <IdP>" on the login page, via the authorization-code flow
  with PKCE.
- First sign-in creates the account automatically, **with no grants**. An
  admin grants roles afterwards exactly as today.
- A required-claim gate decides who may sign in at all (for example
  `groups` contains `whisper-users`), checked on **every** sign-in. Running
  without one must be an explicit choice.
- An admin can re-enable a disabled user (SSO or password).
- Password sign-in can be switched off with a flag, so a deployment can run
  OIDC-only once an OIDC user holds `admin`.
- Everything is audited like password sign-in.

## Non-goals

- OIDC for API clients or workers (token exchange, workload identity).
- More than one IdP at a time.
- Mapping IdP groups to roles (option C below). It can be layered on later
  without redoing this.
- Token refresh, RP-initiated logout, back-channel logout. Sign-out is local.
- Linking an existing password account to an IdP identity. An OIDC sign-in
  always creates or finds an account by (issuer, subject); a migration path
  (`admin link-identity`) can come later.

## Anti-goals (would make this a failure even if it works)

- An IdP identity taking over an existing account by matching username or
  email.
- The IdP reviving a user an admin disabled.
- An OIDC sign-in that bypasses session rotation, CSRF, `--session-ttl` or
  the audit log.
- Hand-rolled JWT/JWKS verification.
- A server that will not start because the IdP is briefly unreachable.

## Constraints

- Existing seams: `server.StartSession` / `ops.CreateSession` create sessions
  (rotation, re-check of credentials in the same transaction, `auth.login`
  audit). OIDC must reuse them, not duplicate them.
- `users.password_hash` is `NOT NULL`. Usernames follow the queue-name
  grammar `^[a-z0-9][a-z0-9-]{0,62}$`.
- Strict CSP on UI responses (no inline script). The login button is a plain
  link/form.
- Session cookie is `SameSite=Lax`, so the IdP's redirect back (a top-level
  GET) carries our cookies. Use the default `query` response mode, not
  `form_post`.
- Dependencies are deliberately few.

## Approaches considered

### Provisioning (decided: B)

- **A. Admin pre-creates and links accounts.** Tightest control; every new
  person needs an admin first.
- **B. Create on first sign-in, no grants, behind an optional required
  claim.** No admin step to get in; access still decided in whisper-network.
  **Chosen.**
- **C. Create on first sign-in, roles synced from IdP groups.** Access fully
  in the IdP, but needs coexistence of IdP-sourced and manual grants and a
  mapping syntax. Deferred.

### Password sign-in when OIDC is on (decided: 3)

1. Always available. 2. Restricted to `admin`. **3. Switchable off by a
flag, default on. Chosen.** Recovery is the offline `admin` CLI.

### Library (decided: 1)

1. **`github.com/coreos/go-oidc/v3` + `golang.org/x/oauth2`.** Discovery,
   JWKS caching and rotation, ID-token verification, code exchange, PKCE.
   Adds go-oidc, oauth2, go-jose. **Chosen:** least security-critical code
   of our own, smallest footprint that does the job.
2. `zitadel/oidc`: more features (refresh, introspection, logout) we don't
   need, much larger dependency tree.
3. Hand-rolled on go-jose: verification (alg choice, key selection, skew,
   `azp`) is where the bugs live.

## Design

### Configuration (`server` command)

| Flag | Env | Meaning |
|---|---|---|
| `--oidc-issuer` | `WHISPER_OIDC_ISSUER` | Issuer URL. Setting it enables OIDC. |
| `--oidc-client-id` | `WHISPER_OIDC_CLIENT_ID` | Required with issuer. |
| `--oidc-client-secret` | `WHISPER_OIDC_CLIENT_SECRET` | Optional (public clients use PKCE alone). Never logged. |
| `--oidc-name` | `WHISPER_OIDC_NAME` | Button label, default `SSO`. |
| `--oidc-scopes` | `WHISPER_OIDC_SCOPES` | Default `openid,email,profile` (`openid` always added). |
| `--oidc-require` | `WHISPER_OIDC_REQUIRE` | `claim=value`, repeatable, all must hold. A string claim must equal the value; an array claim must contain it; a boolean claim matches `true`/`false`. Flag and env var are both split on commas, so a value cannot contain one. |
| `--oidc-allow-any-user` | `WHISPER_OIDC_ALLOW_ANY_USER` | Start without any `--oidc-require`: anyone the IdP authenticates gets an account. |
| `--disable-password-login` | `WHISPER_DISABLE_PASSWORD_LOGIN` | Refuse password sign-in in the UI. |

- The redirect URL is `<--public-url>/ui/oidc/callback`. `--oidc-issuer`
  without `--public-url` refuses to start, as does
  `--disable-password-login` without `--oidc-issuer`, and `--oidc-issuer`
  with neither `--oidc-require` nor `--oidc-allow-any-user` (the error
  names both). With `--oidc-allow-any-user`, log a warning at every start.
- `--oidc-issuer` must be an absolute `https://` URL (`http://` only on a
  loopback host: 127.0.0.0/8, ::1, localhost) and must equal the discovery
  document's `issuer`. The `server` command validates all of this while
  parsing its flags (`server.CheckConfig`), before migrations or the admin
  bootstrap. A plain-`http://` non-loopback `--public-url` with OIDC on is
  warned at startup.
- When `--disable-password-login` is set and no OIDC-linked user holds
  `admin` (linked to the configured issuer: others cannot sign in), log a
  warning at startup (not an error: the first admin may be granted by the
  CLI after the person's first sign-in).

### Schema (migration `0013_oidc.sql`)

```sql
CREATE TABLE user_identities (
  issuer TEXT NOT NULL, subject TEXT NOT NULL,
  user_id INTEGER NOT NULL UNIQUE REFERENCES users ON DELETE CASCADE,
  email TEXT, name TEXT,        -- latest from the IdP, refreshed each sign-in; for admins only
  created_at INTEGER NOT NULL, last_login_at INTEGER,
  PRIMARY KEY (issuer, subject));

CREATE TABLE oidc_logins (
  id TEXT PRIMARY KEY,          -- sha256 of the attempt cookie value (wn_oidc)
  state TEXT NOT NULL, nonce TEXT NOT NULL, verifier TEXT NOT NULL,
  next TEXT NOT NULL, expires_at INTEGER NOT NULL);
```

An OIDC-created user has `password_hash = ''` (no table rebuild; SQLite
cannot drop `NOT NULL` in place). `Server.Login` treats an empty hash as
bad credentials **explicitly** (after the timing-equalizing dummy verify),
never by relying on `VerifyPassword` failing.

### Flow

1. **`GET /ui/oidc/start?next=…`** (no session needed; rate-limited by the
   existing per-IP login limiter). Generate state, nonce, PKCE verifier
   (S256) and a random cookie value; insert an `oidc_logins` row keyed by the
   cookie's hash, expiring in 10 minutes; set `wn_oidc` (HttpOnly, Lax,
   `Path=/ui/oidc`), or, when `CookieSecure`, `__Host-wn_oidc` (Secure,
   `Path=/`, as the prefix requires); redirect to the IdP. 503
   `oidc_unavailable` (with `Retry-After: 5`) until discovery succeeds.
2. **`GET /ui/oidc/callback?code&state`** Look up the row from the attempt
   cookie on the reader pool (no write lock for unknown attempts), then
   **delete** it (single use); clear the cookie. Require the row to be
   unexpired and `state` to match (constant-time). An `error` parameter from
   the IdP is shown as a generic failure, but only after the attempt
   checks: a forged `?error=` without a valid attempt is treated as an
   expired attempt (`oidc_state`), and an IdP error redirect that omits
   `state` (non-conforming) likewise shows the "expired" page. A valid attempt
   with neither `code` nor `error` is refused as `oidc_token` without calling
   the IdP. Exchange the code with the verifier; verify the ID token with
   go-oidc (issuer, audience = client ID, expiry, signature), check `nonce`,
   and require a non-empty `sub`. IdP response bodies are capped at 1 MiB.
3. Check every `--oidc-require` against the ID-token claims, falling back to
   the userinfo endpoint for claims absent from the token. Failure: refuse.
4. **Find or create**, in one transaction:
   - (issuer, subject) linked → that user. If disabled, refuse.
   - Not linked → create the user (empty hash, `must_change_password = 0`,
     no grants), insert the identity, audit `user.create`.
5. Start the session through the existing `StartSession` path (rotation,
   CSRF, TTL, `auth.login`), passing `LoginInfo{Method: oidc, NewUser}`;
   password sign-in passes `LoginInfo{Method: password}`. Update `last_login_at`, `email` (only when
   `email_verified` is true, else NULL) and `name`. Redirect to `safeNext(next)`.

### Usernames

From `preferred_username`, else the local part of a **verified** email (an
unverified one could squat someone else's name), else `oidc-<first 8
hex of sha256(subject)>`. Lowercase; map runs of characters outside
`[a-z0-9-]` to `-`; trim leading `-`; cut to 63. If taken, append `-2`,
`-3`, … (cut to fit). Never matched against existing accounts. The username
is fixed at creation; later IdP changes do not rename it.

### Password paths for OIDC users

- `/ui/password` is not offered (redirect to the dashboard) to SSO users,
  nor to anyone while password sign-in is off; the must-change-password
  gate cannot apply to SSO users since the flag is 0.
- `Ops.ResetPassword` (`admin reset-password`; the UI and the API have no
  reset) refuses an OIDC-linked user (`store.ErrConflict`, "user signs in
  with SSO"; the CLI exits non-zero), so no account has two ways in.

### `--disable-password-login`

- Enforced in the server and the UI. `StartSession` refuses a password
  session (`ErrPasswordLoginDisabled`). The login page shows only the SSO
  button; `POST /ui/login` refuses **first**, before the rate limiter's
  verdict or any password check, with an identical `403` regardless of the
  credentials (no password oracle), counted and logged with reason
  `password_login_disabled`. It is audited as `auth.login_failed` only
  while the per-IP sign-in limiter allows the attempt, so a flood cannot
  fill the audit table.
- Existing password users' sessions keep working until they expire.
- The offline `admin` CLI is unaffected (recovery path), and `admin
  create-user` still works (it prints a note that password sign-in is off).

### Re-enabling a user

Today nothing can undo `user.disable`. Add an admin-only enable, mirroring
disable's surfaces: an **Enable** action on the Users page for disabled
users, and `whisper-network admin enable-user --username U` (disable has no
API route today; none is added for either). It clears `disabled_at` and is
audited `user.enable` (actor the admin, or `admin-cli`). It applies to
password and SSO users alike. This is an admin's decision, so it does not
break the rule that the IdP never revives a disabled user.

### Removal at the IdP

Accepted and documented (README): the gate is checked only at sign-in, so a
person removed from the required group keeps an existing session until it
expires (`--session-ttl`, default 12h). To cut access now, an admin
disables the user, which ends their sessions at once.

### Audit

| Action | When | Actor / details |
|---|---|---|
| `user.create` | First OIDC sign-in | actor `user:<new>`; details `{via:"oidc", issuer}` (never the subject's other claims) |
| `user.enable` | Admin re-enables a user | the admin, or `admin-cli` |
| `auth.login` | Session starts | existing; add `method: "password"|"oidc"` |
| `auth.login_failed` | Refused | existing; reasons add `oidc_unavailable`, `oidc_idp_error`, `oidc_exchange`, `oidc_token`, `oidc_claim`, `disabled`, `password_login_disabled`. Target names the user only when the identity is linked. **Bounded:** callback refusals are audited only when a valid sign-in attempt was consumed; cookieless, unknown, expired and state-mismatch callbacks (`oidc_state`) are logged and counted but not audited; `password_login_disabled` is audited only within the per-IP sign-in limiter; `rate_limited` is not audited (as for passwords). |

Tokens, codes and claim values are never audited or logged.

### Observability

Follows DESIGN.md §10: stable dotted events with the `obs.Field*`
constants, VictoriaMetrics metrics with bounded labels only (never a user,
subject, issuer path or email as a label).

**Metrics**

| Metric | Type | Labels | Why |
|---|---|---|---|
| `whisper_ui_logins_total` | counter | `method` (`password`, `oidc`), `outcome` (`ok`, `bad_credentials`, `disabled`, `rate_limited`, `busy`, `password_login_disabled`, `oidc_unavailable`, `oidc_idp_error`, `oidc_state`, `oidc_exchange`, `oidc_token`, `oidc_claim`) | Sign-in success and failure by cause. Covers password sign-in too, which has no metric today. A spike in `oidc_state` or `oidc_token` is an attack or a misconfiguration; `oidc_claim` is people outside the gate. |
| `whisper_oidc_users_created_total` | counter | — | Account growth from first sign-ins; watch it under `--oidc-allow-any-user`. |
| `whisper_oidc_idp_seconds` | histogram | `op` (`discovery`, `exchange`, `userinfo`) | IdP latency, separate from our own handler time. |
| `whisper_oidc_idp_errors_total` | counter | `op`, `kind` (`network`, `http_status`, `invalid_response`) | IdP failures without parsing logs. |
| `whisper_oidc_provider_ready` | gauge | — | 0 until discovery succeeds, then 1. Alert when 0 for more than a few minutes. |
| `whisper_users` | gauge | `method` (`password`, `oidc`), `state` (`active`, `disabled`) | Updated at startup, on create, disable and enable through the server, and at the periodic stats refresh: users the offline admin CLI creates appear then. |

JWKS refreshes happen inside go-oidc and are not separately counted; a
key-rotation problem shows up as `outcome="oidc_token"`.

**Logs**

| Event | Level | Fields | When |
|---|---|---|---|
| `auth.login` (new) | info | `method`, `user`, `remote`, `new_user` (bool, oidc only) | A UI session starts (logged by `StartSession` from its `LoginInfo`). |
| `auth.denied` (existing) | warn | `method`, `reason` (the outcome values above), `remote`, `user` only when the identity is linked or the username exists | Any refused sign-in. Replaces the existing un-reasoned denial log on the login path. |
| `oidc.provider` (new) | info on success, warn on each failed attempt, error after 5 minutes of failures | `issuer`, `outcome`, `error`, `attempt`, `duration_ms` | Discovery at startup and its retries. |
| `oidc.idp_error` (new) | warn | `op` (`authorize`, `exchange`, `userinfo`), `error` (IdP `error` code, plus `error_description` cut to 200 characters), `status` | The IdP returned an error on the redirect, token or userinfo call (a failed discovery is `oidc.provider`). |
| `auth.error` (new) | error | `method`, `reason` (`username_exhausted`, with `route` and `remote`; `username_lookup`) | A sign-in failed on the server's side; not a refusal, not a `whisper_ui_logins_total` outcome. |
| `admin.change` (existing) | info | as today | `user.create` via OIDC (self-signup; existing `Ops.commit` behaviour) and `user.enable`, alongside their audit entries. |
| `reaper.run` (existing) | debug (unchanged) | add `oidc_logins_deleted` count | Expired sign-in attempts deleted. |
| `server.auth_config` (new) | info / warn | `oidc_issuer`, `oidc_client_id`, `oidc_require` (claim names only), `oidc_allow_any_user`, `ui_login_methods` (list: `password`, `oidc`); warnings carry `setting` | At start with `--oidc-issuer`. Warn on `--oidc-allow-any-user`, on password sign-in disabled with no SSO admin of the configured issuer, and on a plain-`http://` non-loopback `--public-url`. The method list replaces a `password_login` bool: log hygiene (`obs.IsForbiddenField`) forbids keys containing "password". |

**Never logged, audited or used as a label:** client secret, authorization
code, ID/access tokens, state, nonce, PKCE verifier, the attempt cookie,
claim values (other than the derived username, which is already a log
field), and the subject.

Tests assert the metric outcome for each refusal path, and that a captured
log of the full flow contains none of the secrets above.

### Retention

The existing session reaper also deletes expired `oidc_logins` rows (no
audit entry; they hold no decisions).

### IdP availability

Discovery runs at startup in the background with backoff. Until it
succeeds, the SSO button still renders and `/ui/oidc/start` shows "Single
sign-on is unavailable, try again shortly" (`503` with `Retry-After: 5`,
logged). The server always starts; `server.New` builds the provider and
`Server.Start` runs discovery with the other background loops (`Close`
waits for it). The JWKS cache is go-oidc's; the go-oidc Provider is built
from a context carrying only the HTTP client.

### UI

- Login page: "Sign in with <name>" button (a link to `/ui/oidc/start`
  carrying `next`), above or instead of the password form.
- Users page (there is no per-user page today; none is added): a
  "Sign-in" column (`password` or `SSO`) and, for SSO users, the IdP's
  verified email and display name plus last SSO sign-in, so an admin can
  tell `dewey` from `dewey-2` before granting. The verified email is shown
  prominently (or "no verified email"), the display name is labelled "name
  from IdP", and a grant to an SSO user asks for confirmation naming its
  issuer and verified email; `admin grant` prints the same on stderr.
  *(Builder-check call: storing
  email and name is for identification by admins; the "no claims" rule
  applies to audit details and logs, not this table.)*

### Docs

DESIGN.md: §5.1 principals (user via OIDC), schema, audit table, flags.
README: a short "Single sign-on" setup section (IdP redirect URL, required
claim example, going OIDC-only).

## Left to the builder

- Package layout (as built: `internal/auth/oidc` for the protocol wrapper,
  with its own error kinds `KindExchange` / `KindToken`; `internal/server`
  owns attempt state and admission through `Server.BeginOIDC`,
  `TakeOIDCAttempt` and `FinishOIDC`, with `Ops.OIDCSignIn` checking the
  required claims first and returning `*SignInRefused` or
  `ErrNoFreeUsername`; handlers, cookies and refusal metrics/logs/audit in
  `internal/ui`; storage in `internal/store`). Changing `--oidc-issuer`
  orphans existing SSO accounts; there is no relink yet.
- Test strategy. Expect an in-process fake IdP on `httptest` (discovery,
  JWKS, token endpoint, signing key) covering: happy path, wrong/missing
  state, replayed callback, bad nonce, wrong audience, expired token,
  required-claim miss (string and array), disabled user, username collision,
  password login disabled, reset-password refusal, IdP down at startup,
  startup refusal without a gate, enable after disable, and the
  observability assertions above.
- Exact wording of messages and page layout within the existing templates.
