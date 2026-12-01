//go:build ee

package cluster

import (
	"errors"
	"os"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

func TestTokenFormat(t *testing.T) {
	fp := strings.Repeat("ab", 32)
	sec := strings.Repeat("a2", 26)
	tok := Token{CAFingerprint: "sha256:" + fp, Secret: sec}
	s := FormatToken(tok)
	got, err := ParseToken(s)
	if err != nil || got != tok {
		t.Fatalf("round trip: %v %v", got, err)
	}
	bad := []string{
		fp + "_" + sec,
		"sbj_" + strings.ToUpper(fp) + "_" + sec,
		"sbj_" + fp[:63] + "_" + sec,
		"sbj_" + fp + "_" + sec[:51],
		"sbj_" + fp + "_" + sec[:51] + "1",
		"sbj_" + fp + "_" + sec[:51] + "A",
		"sbj_" + fp + "-" + sec,
		"sbj_" + fp[:63] + "g" + "_" + sec,
		s + "a",
	}
	for _, b := range bad {
		if _, err := ParseToken(b); !errors.Is(err, ErrBadToken) {
			t.Errorf("%q: %v", b, err)
		}
	}
}

func TestCreateTokenStoresOnlyAHash(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	now := time.Now()
	s, exp, err := CreateToken(w.dir, now)
	if err != nil {
		t.Fatal(err)
	}
	if !exp.Equal(now.Add(TokenTTL)) {
		t.Fatalf("expires %v", exp)
	}
	tok, err := ParseToken(s)
	if err != nil {
		t.Fatal(err)
	}
	ca, _ := LoadCA(w.dir)
	if tok.CAFingerprint != pki.Fingerprint(ca.Cert) {
		t.Fatal("fingerprint is not the CA's")
	}
	b, _ := os.ReadFile(abs(w.dir, TokensFile))
	if strings.Contains(string(b), tok.Secret) || !strings.Contains(string(b), hashSecret(tok.Secret)) {
		t.Fatalf("file: %s", b)
	}
}

func TestConsumeTokenOnce(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	now := time.Now()
	s, _, _ := CreateToken(w.dir, now)
	tok, _ := ParseToken(s)
	if err := ConsumeToken(w.dir, tok.Secret, now); err != nil {
		t.Fatal(err)
	}
	if err := ConsumeToken(w.dir, tok.Secret, now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("second: %v", err)
	}
	if err := ConsumeToken(w.dir, strings.Repeat("a", 52), now); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("unknown: %v", err)
	}
}

func TestConsumeTokenExpired(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	now := time.Now()
	s, _, _ := CreateToken(w.dir, now)
	tok, _ := ParseToken(s)
	late := now.Add(TokenTTL + time.Second)
	if err := ConsumeToken(w.dir, tok.Secret, late); !errors.Is(err, ErrTokenInvalid) {
		t.Fatalf("got %v", err)
	}
	b, _ := os.ReadFile(abs(w.dir, TokensFile))
	if strings.Contains(string(b), hashSecret(tok.Secret)) {
		t.Fatalf("expired entry kept: %s", b)
	}
}

func TestTokenValidLockedDoesNotSpend(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	now := time.Now()
	s, _, _ := CreateToken(w.dir, now)
	tok, _ := ParseToken(s)
	for i := 0; i < 2; i++ {
		ok, err := tokenValidLocked(w.dir, tok.Secret, now)
		if err != nil || !ok {
			t.Fatalf("valid: %v %v", ok, err)
		}
	}
	if ok, _ := tokenValidLocked(w.dir, tok.Secret, now.Add(2*TokenTTL)); ok {
		t.Fatal("expired token valid")
	}
}

func TestConsumeTokenConcurrent(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	now := time.Now()
	s, _, _ := CreateToken(w.dir, now)
	tok, _ := ParseToken(s)
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins := 0
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ConsumeToken(w.dir, tok.Secret, now) == nil {
				mu.Lock()
				wins++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if wins != 1 {
		t.Fatalf("%d winners", wins)
	}
}

func TestCreateTokenOnFollower(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	f := addMember(t, w, "node-b", "auto", Options{})
	if _, _, err := CreateToken(f.dir, time.Now()); !errors.Is(err, ErrNotWriter) {
		t.Fatalf("got %v", err)
	}
}

func TestTokenFileMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("file modes")
	}
	w := newWriter(t, "node-a", Options{})
	CreateToken(w.dir, time.Now())
	fi, err := os.Stat(abs(w.dir, TokensFile))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("%v %v", fi, err)
	}
}
