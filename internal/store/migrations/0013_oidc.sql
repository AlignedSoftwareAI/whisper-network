-- OIDC single sign-on for the UI: identity links and in-flight login state.
-- An OIDC-created user has password_hash = '' (SQLite cannot drop NOT NULL
-- in place, and Server.Login refuses an empty hash explicitly).

CREATE TABLE user_identities (
  issuer TEXT NOT NULL, subject TEXT NOT NULL,
  user_id INTEGER NOT NULL UNIQUE REFERENCES users ON DELETE CASCADE,
  email TEXT, name TEXT,        -- latest from the IdP, refreshed each sign-in; for admins only
  created_at INTEGER NOT NULL, last_login_at INTEGER,
  PRIMARY KEY (issuer, subject));

CREATE TABLE oidc_logins (
  id TEXT PRIMARY KEY,          -- sha256 of the wn_oidc cookie value
  state TEXT NOT NULL, nonce TEXT NOT NULL, verifier TEXT NOT NULL,
  next TEXT NOT NULL, expires_at INTEGER NOT NULL);
CREATE INDEX oidc_logins_expires ON oidc_logins(expires_at);
