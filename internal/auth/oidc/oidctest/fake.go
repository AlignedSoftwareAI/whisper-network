// Package oidctest is an in-process OpenID Connect identity provider for
// tests: discovery, JWKS, token and userinfo endpoints on httptest, signing
// RS256 ID tokens with a key made per fake. The browser hop to the
// authorization endpoint is simulated by Authorize.
package oidctest

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	jose "github.com/go-jose/go-jose/v4"
)

// DefaultSubject is the sub claim of ID tokens unless SetClaims overrides it.
const DefaultSubject = "fake-subject-1"

const keyID = "fake-key-1"

// Fake is a fake IdP. Its zero value is not usable; create one with New. All
// methods are safe for concurrent use.
type Fake struct {
	t   testing.TB
	srv *httptest.Server
	key *rsa.PrivateKey

	mu            sync.Mutex
	claims        map[string]any
	userinfo      map[string]any
	failDiscovery bool
	nonceOverride string
	audience      string
	expiry        time.Duration
	noUserinfo    bool   // userinfo_endpoint not advertised
	userinfoSub   string // overrides userinfo's sub when non-empty
	userinfoFail  int    // userinfo HTTP status when non-zero
	lastIDToken   string
	lastAccess    string
	codes         map[string]authRequest
	tokens        map[string]string // access token -> sub
}

type authRequest struct {
	clientID, redirectURI, nonce, challenge string
}

// New starts a fake IdP that is closed when the test ends.
func New(t testing.TB) *Fake {
	t.Helper()
	// 1024 bits (the smallest Go allows) keeps per-fake key generation fast;
	// this key only ever signs test tokens.
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	if err != nil {
		t.Fatalf("oidctest: generate key: %v", err)
	}
	f := &Fake{
		t:      t,
		key:    key,
		expiry: 5 * time.Minute,
		codes:  map[string]authRequest{},
		tokens: map[string]string{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /.well-known/openid-configuration", f.discovery)
	mux.HandleFunc("GET /jwks", f.jwks)
	mux.HandleFunc("POST /token", f.token)
	mux.HandleFunc("GET /userinfo", f.userinfoHandler)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

// URL is the issuer URL.
func (f *Fake) URL() string { return f.srv.URL }

// SetClaims sets extra ID-token claims. They override the defaults (sub),
// but iss, aud, exp, iat and nonce are always set by the fake.
func (f *Fake) SetClaims(c map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.claims = maps.Clone(c)
}

// SetUserinfo sets the claims the userinfo endpoint returns besides sub.
func (f *Fake) SetUserinfo(c map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userinfo = maps.Clone(c)
}

// SetUserinfoAdvertised controls whether discovery advertises the userinfo
// endpoint (default true). Set it before the Provider discovers.
func (f *Fake) SetUserinfoAdvertised(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.noUserinfo = !on
}

// SetUserinfoSubject makes userinfo return sub instead of the ID token's;
// "" restores the real one.
func (f *Fake) SetUserinfoSubject(sub string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userinfoSub = sub
}

// FailUserinfo makes userinfo answer with HTTP status (for example 500);
// 0 restores normal answers.
func (f *Fake) FailUserinfo(status int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.userinfoFail = status
}

// LastTokens returns the ID token and access token most recently issued,
// so tests can assert they never reach logs.
func (f *Fake) LastTokens() (idToken, accessToken string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.lastIDToken, f.lastAccess
}

// FailDiscovery makes the discovery document return 503 while fail is true.
func (f *Fake) FailDiscovery(fail bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failDiscovery = fail
}

// SetNonceOverride makes ID tokens carry nonce n instead of the one from the
// authorization request; "" restores the real one.
func (f *Fake) SetNonceOverride(n string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.nonceOverride = n
}

// SetAudience makes ID tokens carry aud a instead of the client ID; ""
// restores the client ID.
func (f *Fake) SetAudience(a string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audience = a
}

// SetExpiry sets the ID-token lifetime from issue; negative issues expired
// tokens. Default 5 minutes.
func (f *Fake) SetExpiry(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.expiry = d
}

// Authorize simulates the browser visiting authURL and the user consenting:
// it checks the request, records its nonce and PKCE challenge, and returns
// the code and state the IdP would redirect back with.
func (f *Fake) Authorize(authURL string) (code, state string) {
	f.t.Helper()
	u, err := url.Parse(authURL)
	if err != nil {
		f.t.Fatalf("oidctest: parse auth URL: %v", err)
	}
	if !strings.HasPrefix(authURL, f.srv.URL+"/authorize?") {
		f.t.Fatalf("oidctest: auth URL %q is not this IdP's authorization endpoint", u.Path)
	}
	q := u.Query()
	for _, k := range []string{"client_id", "redirect_uri", "state", "nonce", "code_challenge"} {
		if q.Get(k) == "" {
			f.t.Fatalf("oidctest: auth URL lacks %s", k)
		}
	}
	if q.Get("response_type") != "code" {
		f.t.Fatalf("oidctest: response_type %q, want code", q.Get("response_type"))
	}
	if q.Get("code_challenge_method") != "S256" {
		f.t.Fatalf("oidctest: code_challenge_method %q, want S256", q.Get("code_challenge_method"))
	}
	if !strings.Contains(" "+q.Get("scope")+" ", " openid ") {
		f.t.Fatalf("oidctest: scope %q lacks openid", q.Get("scope"))
	}
	code = randString()
	f.mu.Lock()
	f.codes[code] = authRequest{
		clientID:    q.Get("client_id"),
		redirectURI: q.Get("redirect_uri"),
		nonce:       q.Get("nonce"),
		challenge:   q.Get("code_challenge"),
	}
	f.mu.Unlock()
	return code, q.Get("state")
}

func (f *Fake) discovery(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	fail, noUserinfo := f.failDiscovery, f.noUserinfo
	f.mu.Unlock()
	if fail {
		http.Error(w, "unavailable", http.StatusServiceUnavailable)
		return
	}
	doc := map[string]any{
		"issuer":                                f.srv.URL,
		"authorization_endpoint":                f.srv.URL + "/authorize",
		"token_endpoint":                        f.srv.URL + "/token",
		"jwks_uri":                              f.srv.URL + "/jwks",
		"userinfo_endpoint":                     f.srv.URL + "/userinfo",
		"response_types_supported":              []string{"code"},
		"subject_types_supported":               []string{"public"},
		"id_token_signing_alg_values_supported": []string{"RS256"},
		"code_challenge_methods_supported":      []string{"S256"},
	}
	if noUserinfo {
		delete(doc, "userinfo_endpoint")
	}
	writeJSON(w, http.StatusOK, doc)
}

func (f *Fake) jwks(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{
		Key: &f.key.PublicKey, KeyID: keyID, Algorithm: string(jose.RS256), Use: "sig",
	}}})
}

func tokenError(w http.ResponseWriter, code, desc string) {
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": code, "error_description": desc})
}

func (f *Fake) token(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		tokenError(w, "invalid_request", "bad form")
		return
	}
	clientID, _, ok := r.BasicAuth()
	if !ok {
		clientID = r.PostForm.Get("client_id")
	}
	if r.PostForm.Get("grant_type") != "authorization_code" {
		tokenError(w, "unsupported_grant_type", "want authorization_code")
		return
	}
	code := r.PostForm.Get("code")
	f.mu.Lock()
	req, found := f.codes[code]
	delete(f.codes, code) // single use
	f.mu.Unlock()
	switch {
	case !found:
		tokenError(w, "invalid_grant", "unknown or used code")
		return
	case clientID != req.clientID:
		tokenError(w, "invalid_client", "client mismatch")
		return
	case r.PostForm.Get("redirect_uri") != req.redirectURI:
		tokenError(w, "invalid_grant", "redirect_uri mismatch")
		return
	}
	sum := sha256.Sum256([]byte(r.PostForm.Get("code_verifier")))
	if subtle.ConstantTimeCompare([]byte(base64.RawURLEncoding.EncodeToString(sum[:])), []byte(req.challenge)) != 1 {
		tokenError(w, "invalid_grant", "PKCE verification failed")
		return
	}

	f.mu.Lock()
	claims := map[string]any{"sub": DefaultSubject}
	maps.Copy(claims, f.claims)
	now := time.Now()
	claims["iss"] = f.srv.URL
	claims["aud"] = req.clientID
	if f.audience != "" {
		claims["aud"] = f.audience
	}
	claims["iat"] = now.Unix()
	claims["exp"] = now.Add(f.expiry).Unix()
	claims["nonce"] = req.nonce
	if f.nonceOverride != "" {
		claims["nonce"] = f.nonceOverride
	}
	access := randString()
	f.tokens[access], _ = claims["sub"].(string)
	f.mu.Unlock()

	idToken, err := f.sign(claims)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	f.mu.Lock()
	f.lastIDToken, f.lastAccess = idToken, access
	f.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token": access,
		"token_type":   "Bearer",
		"expires_in":   300,
		"id_token":     idToken,
	})
}

func (f *Fake) userinfoHandler(w http.ResponseWriter, r *http.Request) {
	tok, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	sub, found := f.tokens[tok]
	out := maps.Clone(f.userinfo)
	subOverride, fail := f.userinfoSub, f.userinfoFail
	f.mu.Unlock()
	if fail != 0 {
		http.Error(w, "userinfo failure", fail)
		return
	}
	if !ok || !found {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token"`)
		http.Error(w, "invalid token", http.StatusUnauthorized)
		return
	}
	if out == nil {
		out = map[string]any{}
	}
	out["sub"] = sub
	if subOverride != "" {
		out["sub"] = subOverride
	}
	writeJSON(w, http.StatusOK, out)
}

func (f *Fake) sign(claims map[string]any) (string, error) {
	signer, err := jose.NewSigner(jose.SigningKey{Algorithm: jose.RS256, Key: f.key},
		(&jose.SignerOptions{}).WithType("JWT").WithHeader("kid", keyID))
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	jws, err := signer.Sign(payload)
	if err != nil {
		return "", err
	}
	return jws.CompactSerialize()
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func randString() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return base64.RawURLEncoding.EncodeToString(b)
}
