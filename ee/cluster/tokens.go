//go:build ee

package cluster

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

// TokenTTL is how long a join token stays valid.
const TokenTTL = time.Hour

var (
	// ErrBadToken: the string is not shaped like a join token.
	ErrBadToken = errors.New("cluster: not a join token")
	// ErrTokenInvalid: one answer for an unknown, a used and an expired token.
	ErrTokenInvalid = errors.New("cluster: join token unknown, used or expired")
)

const (
	tokenPrefix    = "sbj_"
	tokenHexLen    = 64
	tokenSecretLen = 52
)

// Token is a join token: the CA fingerprint the joiner pins, and the secret.
type Token struct {
	CAFingerprint string // "sha256:<hex>"
	Secret        string
}

// FormatToken renders t as sbj_<64 hex>_<52 base32>.
func FormatToken(t Token) string {
	return tokenPrefix + strings.TrimPrefix(t.CAFingerprint, "sha256:") + "_" + t.Secret
}

// ParseToken is the strict inverse of FormatToken. The error never repeats
// the input.
func ParseToken(s string) (Token, error) {
	rest, ok := strings.CutPrefix(s, tokenPrefix)
	if !ok || len(rest) != tokenHexLen+1+tokenSecretLen || rest[tokenHexLen] != '_' {
		return Token{}, ErrBadToken
	}
	fp, secret := rest[:tokenHexLen], rest[tokenHexLen+1:]
	for _, c := range []byte(fp) {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return Token{}, ErrBadToken
		}
	}
	for _, c := range []byte(secret) {
		if !(c >= 'a' && c <= 'z' || c >= '2' && c <= '7') {
			return Token{}, ErrBadToken
		}
	}
	return Token{CAFingerprint: "sha256:" + fp, Secret: secret}, nil
}

type tokenEntry struct {
	Hash      string    `json:"hash"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type tokenFile struct {
	Tokens []tokenEntry `json:"tokens"`
}

func hashSecret(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

func readTokens(dataDir string) (tokenFile, error) {
	b, err := os.ReadFile(abs(dataDir, TokensFile))
	if errors.Is(err, os.ErrNotExist) {
		return tokenFile{}, nil
	}
	if err != nil {
		return tokenFile{}, err
	}
	var f tokenFile
	if err := json.Unmarshal(b, &f); err != nil {
		return tokenFile{}, fmt.Errorf("cluster: %s is not valid", TokensFile)
	}
	return f, nil
}

func writeTokens(dataDir string, f tokenFile) error {
	if f.Tokens == nil {
		f.Tokens = []tokenEntry{}
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	return writeDurable(abs(dataDir, TokensFile), append(b, '\n'))
}

// live returns the entries not expired at now.
func (f tokenFile) live(now time.Time) []tokenEntry {
	out := make([]tokenEntry, 0, len(f.Tokens))
	for _, e := range f.Tokens {
		if now.Before(e.ExpiresAt) {
			out = append(out, e)
		}
	}
	return out
}

// find compares the secret's hash with every entry in constant time, never
// stopping early. It returns the index of a live match, or -1.
func (f tokenFile) find(secret string, now time.Time) int {
	h := []byte(hashSecret(secret))
	idx := -1
	for i, e := range f.Tokens {
		eq := subtle.ConstantTimeCompare(h, []byte(e.Hash))
		if eq == 1 && now.Before(e.ExpiresAt) {
			idx = i
		}
	}
	return idx
}

// CreateToken mints a join token on the writer. Only the hash of the secret
// is stored; expired entries are pruned on the way.
func CreateToken(dataDir string, now time.Time) (token string, expires time.Time, err error) {
	err = withNodeLock(dataDir, func() error {
		id, err := LoadIdentity(dataDir)
		if err != nil {
			return err
		}
		st, err := NewStateStore(dataDir).readMember()
		if err != nil {
			return err
		}
		if st.Writer != id.NodeID {
			return ErrNotWriter
		}
		ca, err := LoadCA(dataDir)
		if err != nil {
			return err
		}
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return err
		}
		secret := strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(raw))
		f, err := readTokens(dataDir)
		if err != nil {
			return err
		}
		expires = now.Add(TokenTTL)
		f.Tokens = append(f.live(now), tokenEntry{Hash: hashSecret(secret), CreatedAt: now, ExpiresAt: expires})
		if err := writeTokens(dataDir, f); err != nil {
			return err
		}
		token = FormatToken(Token{CAFingerprint: pki.Fingerprint(ca.Cert), Secret: secret})
		return nil
	})
	if err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

// ConsumeToken spends the token with this secret: nil for the first valid
// presentation, ErrTokenInvalid for every later, unknown or expired one.
func ConsumeToken(dataDir, secret string, now time.Time) error {
	return withNodeLock(dataDir, func() error { return consumeTokenLocked(dataDir, secret, now) })
}

// tokenValidLocked reports whether the secret is live, without spending it.
// The caller holds the node lock.
func tokenValidLocked(dataDir, secret string, now time.Time) (bool, error) {
	f, err := readTokens(dataDir)
	if err != nil {
		return false, err
	}
	return f.find(secret, now) >= 0, nil
}

// consumeTokenLocked is ConsumeToken for a caller holding the node lock. A
// refusal also prunes expired entries (a write).
func consumeTokenLocked(dataDir, secret string, now time.Time) error {
	f, err := readTokens(dataDir)
	if err != nil {
		return err
	}
	i := f.find(secret, now)
	live := f.live(now)
	if i < 0 {
		if len(live) != len(f.Tokens) {
			if err := writeTokens(dataDir, tokenFile{Tokens: live}); err != nil {
				return err
			}
		}
		return ErrTokenInvalid
	}
	hit := f.Tokens[i].Hash
	rest := make([]tokenEntry, 0, len(live))
	for _, e := range live {
		if e.Hash != hit {
			rest = append(rest, e)
		}
	}
	return writeTokens(dataDir, tokenFile{Tokens: rest})
}
