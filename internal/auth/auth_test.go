package auth

import (
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestHashAndVerifyPassword(t *testing.T) {
	h := HashPassword("hunter2")
	if !strings.HasPrefix(h, "$argon2id$v=19$m=65536,t=1,p=4$") {
		t.Fatalf("unexpected hash format: %q", h)
	}
	if !VerifyPassword(h, "hunter2") {
		t.Error("correct password rejected")
	}
	if VerifyPassword(h, "hunter3") {
		t.Error("wrong password accepted")
	}
	if h2 := HashPassword("hunter2"); h2 == h {
		t.Error("salt not random: two hashes identical")
	}
}

func TestVerifyPasswordMalformed(t *testing.T) {
	for _, bad := range []string{
		"", "plaintext", "$argon2id$v=19$m=abc,t=1,p=4$xx$yy",
		"$argon2id$v=19$m=65536,t=1,p=4$!!notb64!!$zz",
		"$argon2i$v=19$m=65536,t=1,p=4$c2FsdA$aGFzaA",
	} {
		if VerifyPassword(bad, "x") {
			t.Errorf("malformed hash %q verified", bad)
		}
	}
}

func TestLoadOrCreateSecret(t *testing.T) {
	p := filepath.Join(t.TempDir(), ".secret")
	s1, err := LoadOrCreateSecret(p)
	if err != nil {
		t.Fatalf("create: %v", err)
	}
	if len(s1) != 32 {
		t.Fatalf("len = %d", len(s1))
	}
	s2, err := LoadOrCreateSecret(p)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if string(s1) != string(s2) {
		t.Error("secret not persisted")
	}
	if _, err := os.Stat(p); err != nil {
		t.Errorf("secret file missing: %v", err)
	}
}

func TestTokenSignVerify(t *testing.T) {
	s := TokenSigner{Secret: []byte("0123456789abcdef0123456789abcdef")}
	now := time.Unix(1_700_000_000, 0)
	tok := s.Sign("site1", now, time.Hour)

	if !s.Verify(tok, "site1", now.Add(30*time.Minute)) {
		t.Error("valid token rejected")
	}
	if s.Verify(tok, "site1", now.Add(2*time.Hour)) {
		t.Error("expired token accepted")
	}
	if s.Verify(tok, "site2", now) {
		t.Error("token accepted for wrong site")
	}
	if s.Verify(tok+"x", "site1", now) {
		t.Error("tampered token accepted")
	}
	other := TokenSigner{Secret: []byte("differentsecretdifferentsecret!!")}
	if other.Verify(tok, "site1", now) {
		t.Error("token verified with wrong secret")
	}
	if s.Verify("garbage", "site1", now) || s.Verify("", "site1", now) {
		t.Error("garbage token accepted")
	}
}

func TestVerifyCache(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := NewVerifyCache(5 * time.Minute)
	c.Now = func() time.Time { return now }

	if c.Check("k") {
		t.Error("empty cache hit")
	}
	c.Put("k")
	if !c.Check("k") {
		t.Error("cached key missed")
	}
	now = now.Add(6 * time.Minute)
	if c.Check("k") {
		t.Error("expired entry hit")
	}
}

func TestLimiter(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	l := NewLimiter(60, 3) // 60 per hour, burst 3
	l.Now = func() time.Time { return now }

	for i := 0; i < 3; i++ {
		if !l.Allow("ip1") {
			t.Fatalf("burst request %d denied", i)
		}
	}
	if l.Allow("ip1") {
		t.Error("over-burst request allowed")
	}
	if !l.Allow("ip2") {
		t.Error("independent key denied")
	}
	now = now.Add(time.Minute) // 60/h = 1 per minute refill
	if !l.Allow("ip1") {
		t.Error("refilled request denied")
	}
	if l.Allow("ip1") {
		t.Error("second request after single refill allowed")
	}
	l.Reset("ip1")
	if !l.Allow("ip1") {
		t.Error("request after a reset denied")
	}
}

func TestLoadSecretNeverCreates(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, ".secret")
	if _, err := LoadSecret(p); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("missing file: want fs.ErrNotExist, got %v", err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("LoadSecret created %d entries", len(es))
	}
	if err := os.WriteFile(p, make([]byte, 31), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadSecret(p); err == nil {
		t.Fatal("a 31-byte secret was accepted")
	}
	want := bytes.Repeat([]byte{7}, 32)
	if err := os.WriteFile(p, want, 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := LoadSecret(p)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("got %v, %v", got, err)
	}
}

func TestClientNet(t *testing.T) {
	for _, c := range []struct{ in, want string }{
		{"203.0.113.7", "203.0.113.7"},
		{"::ffff:203.0.113.7", "203.0.113.7"},
		{"2001:db8:a:b:1:2:3:4", "2001:db8:a:b::/64"},
		{"2001:db8:a:b::ffff", "2001:db8:a:b::/64"},
		{"not an address", "not an address"},
		{"", ""},
	} {
		if got := ClientNet(c.in); got != c.want {
			t.Errorf("ClientNet(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

// However many passwords arrive at once, only so many are hashed at a time:
// each takes 64 MiB.
func TestHashesRunFewAtATime(t *testing.T) {
	hash := HashPassword("secret")
	for range cap(hashing) {
		hashing <- struct{}{}
	}
	done := make(chan bool, 2)
	go func() { done <- VerifyPassword(hash, "secret") }()
	go func() { done <- HashPassword("other") != "" }()
	time.Sleep(300 * time.Millisecond)
	if n := len(done); n != 0 {
		t.Errorf("%d more were hashed at once", n)
	}
	for range cap(hashing) {
		<-hashing
	}
	for range 2 {
		if !<-done {
			t.Error("a password that had to wait was refused")
		}
	}
	if n := cap(hashing); n < 2 || n > 8 {
		t.Errorf("%d at a time", n)
	}
}
