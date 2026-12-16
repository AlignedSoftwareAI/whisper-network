package auth

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/deweysasser/whisper-network/internal/store"
)

func TestDeriveUsername(t *testing.T) {
	h := sha256.Sum256([]byte("s"))
	fb := "oidc-" + hex.EncodeToString(h[:])[:8]
	tests := []struct {
		name                   string
		preferred, email, subj string
		want                   string
		wantLen                int
	}{
		{"dots", "Dewey.Sasser", "", "s", "dewey-sasser", 0},
		{"email", "", "Dewey@x.org", "s", "dewey", 0},
		{"accent", "José", "", "s", "jos", 0},
		{"cjk", "王小明", "", "s", fb, 0},
		{"junk", "--", "_@x", "s", fb, 0},
		{"long", strings.Repeat("a", 80), "", "s", "", 63},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := DeriveUsername(tc.preferred, tc.email, tc.subj)
			if tc.want != "" && got != tc.want {
				t.Fatalf("got %q want %q", got, tc.want)
			}
			if tc.wantLen != 0 && len(got) != tc.wantLen {
				t.Fatalf("len %d want %d", len(got), tc.wantLen)
			}
			if !store.ValidQueueName(got) {
				t.Fatalf("%q not valid", got)
			}
		})
	}
}

func TestUsernameCandidate(t *testing.T) {
	if got := UsernameCandidate("dewey", 2); got != "dewey-2" {
		t.Fatalf("got %q", got)
	}
	if got := UsernameCandidate("dewey", 1); got != "dewey" {
		t.Fatalf("got %q", got)
	}
	got := UsernameCandidate(strings.Repeat("a", 63), 12)
	if len(got) != 63 || !strings.HasSuffix(got, "-12") {
		t.Fatalf("got %q", got)
	}
	// trailing '-' trimmed before suffix
	got = UsernameCandidate(strings.Repeat("a", 59)+"-bcd", 12)
	if strings.Contains(got, "--") || !store.ValidQueueName(got) {
		t.Fatalf("got %q", got)
	}
}

func TestParseClaimRequirement(t *testing.T) {
	r, err := ParseClaimRequirement("groups=whisper-users")
	if err != nil || r.Name != "groups" || r.Value != "whisper-users" {
		t.Fatalf("got %+v %v", r, err)
	}
	for _, s := range []string{"=x", "x=", "x", ""} {
		if _, err := ParseClaimRequirement(s); err == nil {
			t.Errorf("%q: want error", s)
		}
	}
	r, err = ParseClaimRequirement("a=b=c")
	if err != nil || r.Name != "a" || r.Value != "b=c" {
		t.Fatalf("got %+v %v", r, err)
	}
}

func TestMatchClaims(t *testing.T) {
	claims := map[string]any{
		"role":   "admin",
		"groups": []any{"a", "whisper-users", 3.0},
		"ok":     true,
		"str":    "true",
		"n":      float64(1),
	}
	tests := []struct {
		name   string
		reqs   []ClaimRequirement
		failed string
		ok     bool
	}{
		{"string hit", []ClaimRequirement{{"role", "admin"}}, "", true},
		{"string miss", []ClaimRequirement{{"role", "user"}}, "role", false},
		{"array hit", []ClaimRequirement{{"groups", "whisper-users"}}, "", true},
		{"array miss", []ClaimRequirement{{"groups", "other"}}, "groups", false},
		{"array non-string elem", []ClaimRequirement{{"groups", "3"}}, "groups", false},
		{"bool true", []ClaimRequirement{{"ok", "true"}}, "", true},
		{"bool false mismatch", []ClaimRequirement{{"ok", "false"}}, "ok", false},
		{"string true vs bool req", []ClaimRequirement{{"str", "true"}}, "", true},
		{"missing", []ClaimRequirement{{"nope", "x"}}, "nope", false},
		{"number", []ClaimRequirement{{"n", "1"}}, "n", false},
		{"all-of pass", []ClaimRequirement{{"role", "admin"}, {"groups", "a"}}, "", true},
		{"all-of fail second", []ClaimRequirement{{"role", "admin"}, {"groups", "z"}}, "groups", false},
		{"none", nil, "", true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f, ok := MatchClaims(claims, tc.reqs)
			if f != tc.failed || ok != tc.ok {
				t.Fatalf("got (%q,%v) want (%q,%v)", f, ok, tc.failed, tc.ok)
			}
		})
	}
}
