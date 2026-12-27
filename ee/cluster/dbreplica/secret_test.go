//go:build ee

package dbreplica

import (
	"strings"
	"testing"
)

func TestPasswordHas32CharactersOfEveryKind(t *testing.T) {
	secret := []byte("0123456789abcdef0123456789abcdef")
	// Every node and every version has to come to the same one.
	if got := Password(secret, siteA, "db"); got != password {
		t.Errorf("Password = %q, want %q", got, password)
	}
	const upper, lower, digit, special = "ABCDEFGHIJKLMNOPQRSTUVWXYZ", "abcdefghijklmnopqrstuvwxyz", "0123456789", "-_"
	seen := map[string]bool{}
	for _, p := range []string{
		Password(secret, siteA, "db"),
		Password(secret, siteB, "db"),
		Password(secret, siteA, "db2"),
		Password([]byte("another secret"), siteA, "db"),
	} {
		if len(p) != 32 {
			t.Errorf("%d characters", len(p))
		}
		for _, kind := range []string{upper, lower, digit, special} {
			if !strings.ContainsAny(p, kind) {
				t.Errorf("%q has none of %s", p, kind)
			}
		}
		if rest := strings.Trim(p, upper+lower+digit+special); rest != "" {
			t.Errorf("%q would need quoting", p)
		}
		seen[p] = true
	}
	if len(seen) != 4 {
		t.Errorf("%d passwords for four databases", len(seen))
	}
}
