package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
)

// usernameRE mirrors store.ValidQueueName; auth must not import store.
var usernameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

var nonUsernameRun = regexp.MustCompile(`[^a-z0-9-]+`)

const maxUsernameLen = 63

// sanitizeUsername lowercases s, collapses runs of disallowed characters to
// '-', trims leading/trailing '-' and caps the length at 63.
func sanitizeUsername(s string) string {
	s = nonUsernameRun.ReplaceAllString(strings.ToLower(s), "-")
	s = strings.Trim(s, "-")
	if len(s) > maxUsernameLen {
		s = s[:maxUsernameLen]
	}
	return strings.TrimRight(s, "-")
}

// DeriveUsername builds a valid username from the preferred_username claim,
// then the email local part, falling back to "oidc-" plus 8 hex characters of
// sha256(subject).
func DeriveUsername(preferred, email, subject string) string {
	local, _, _ := strings.Cut(email, "@")
	for _, src := range []string{preferred, local} {
		if u := sanitizeUsername(src); usernameRE.MatchString(u) {
			return u
		}
	}
	h := sha256.Sum256([]byte(subject))
	return "oidc-" + hex.EncodeToString(h[:])[:8]
}

// UsernameCandidate returns base for n<=1, else base+"-"+n, truncating base so
// the result fits in 63 characters.
func UsernameCandidate(base string, n int) string {
	if n <= 1 {
		return base
	}
	suffix := "-" + strconv.Itoa(n)
	if max := maxUsernameLen - len(suffix); len(base) > max {
		base = strings.TrimRight(base[:max], "-")
	}
	return base + suffix
}

// ClaimRequirement is a required name=value claim.
type ClaimRequirement struct {
	Name, Value string
}

// ParseClaimRequirement parses "name=value", splitting on the first '='.
func ParseClaimRequirement(s string) (ClaimRequirement, error) {
	name, value, ok := strings.Cut(s, "=")
	if !ok || name == "" || value == "" {
		return ClaimRequirement{}, fmt.Errorf("invalid claim requirement %q: want name=value", s)
	}
	return ClaimRequirement{Name: name, Value: value}, nil
}

// MatchClaims checks that every requirement is satisfied (all-of). On failure
// it returns the name (never the value) of the first unmet claim.
func MatchClaims(claims map[string]any, reqs []ClaimRequirement) (failed string, ok bool) {
	for _, r := range reqs {
		if !claimMatches(claims[r.Name], r.Value) {
			return r.Name, false
		}
	}
	return "", true
}

func claimMatches(v any, want string) bool {
	switch c := v.(type) {
	case string:
		return c == want
	case []any:
		for _, e := range c {
			if s, ok := e.(string); ok && s == want {
				return true
			}
		}
	case bool:
		return strconv.FormatBool(c) == want
	}
	return false
}
