package httpapi

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// Upload tokens let an agent upload files with its own HTTP client instead of
// passing them to an MCP tool as arguments, which a model can only do by
// writing them out token by token. open_upload issues one; WebDAV and the
// JSON API's file upload accept it.
//
// They live in memory and nowhere else. A credential that lasts minutes has
// no business in the filesystem database, and a restart that invalidates all
// of them costs an agent one more open_upload call.
const (
	// uploadTokenIdle is how long a token survives after its last request
	// ENDS. Counting from the end is what keeps a long upload from losing its
	// token halfway.
	uploadTokenIdle = 5 * time.Minute
	// uploadTokenMaxAge caps a token however it is used. Without it a leaked
	// token — the result sits in an agent's transcript — could be kept alive
	// indefinitely by touching it every few minutes.
	uploadTokenMaxAge = 60 * time.Minute
	// uploadTokensPerSite bounds one site's live tokens; opening another
	// evicts the oldest.
	uploadTokensPerSite = 5
	// uploadTokensMax is the instance-wide backstop.
	uploadTokensMax = 10000
)

// errTooManyUploads is shown to the agent as-is.
var errTooManyUploads = errors.New("too many open uploads on this instance, try again later")

type uploadToken struct {
	viewID  string // the revocation handle
	editID  string // the one site the token opens
	account string // the account that opened it, for the provenance record
	role    string // the standing it opened the site with (roleOwner, roleAdmin), with account
	// pwHash is the edit-password hash a token opened with the edit password
	// (no role) was authenticated against: the token holds only while the
	// site's hash is still this one (uploadTokenStands).
	pwHash string
	// writeOnly: the connection that opened it may not read the site, so
	// neither may the token (uploadTokens.writeOnly).
	writeOnly bool
	issuedAt  time.Time
	lastSeen  time.Time
	inflight  int
	// seq orders tokens by minting, which issuedAt cannot: tokens minted
	// within one clock tick share it (Windows' clock moves in steps of up to
	// 15.6 ms).
	seq uint64
}

// live reports whether t may start a request at now.
func (t *uploadToken) live(now time.Time) bool {
	if !now.Before(t.issuedAt.Add(uploadTokenMaxAge)) {
		return false
	}
	return t.inflight > 0 || now.Before(t.lastSeen.Add(uploadTokenIdle))
}

// uploadTokens is the registry. It is keyed by sha256(secret) and never holds
// the secret itself.
type uploadTokens struct {
	mu      sync.Mutex
	now     func() time.Time
	perSite int
	max     int
	m       map[string]*uploadToken
	seq     uint64 // the last token's seq
}

func newUploadTokens(now func() time.Time) *uploadTokens {
	return &uploadTokens{
		now:     now,
		perSite: uploadTokensPerSite,
		max:     uploadTokensMax,
		m:       make(map[string]*uploadToken),
	}
}

func hashUploadToken(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// issueAs mints a token for one site, opened by account in role (roleOwner
// or roleAdmin; its uploads are recorded as that account's), or with the
// edit password whose hash is pwHash (account and role empty): the hash the
// caller authenticated against, read with the site, never re-read here. It
// returns the secret -- the only moment it exists outside the caller -- and
// the time the token dies however it is used. Every use re-checks what
// opened it (uploadTokenStands), so a token minted in the moment after a
// transfer or a rotate revoked the site's tokens is refused all the same.
// writeOnly makes it a token that uploads and reads nothing back.
func (u *uploadTokens) issueAs(viewID, editID, account, role, pwHash string, writeOnly bool) (string, time.Time, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	u.pruneLocked(now)

	count, oldestKey := 0, ""
	var oldest uint64
	for k, t := range u.m {
		if t.viewID != viewID {
			continue
		}
		count++
		if oldestKey == "" || t.seq < oldest {
			oldestKey, oldest = k, t.seq
		}
	}
	if count >= u.perSite {
		delete(u.m, oldestKey)
	}
	if len(u.m) >= u.max {
		return "", time.Time{}, errTooManyUploads
	}
	secret := ids.NewUploadToken()
	if role != "" {
		pwHash = "" // an account's token stands on the account, not a password
	}
	u.seq++
	u.m[hashUploadToken(secret)] = &uploadToken{viewID: viewID, editID: editID, account: account, role: role, pwHash: pwHash, writeOnly: writeOnly, issuedAt: now, lastSeen: now, seq: u.seq}
	return secret, now.Add(uploadTokenMaxAge), nil
}

// begin admits one request presenting secret for the site editID. ok=false is
// a refusal — unknown, expired, or another site's token. On success, end must
// be called when the request finishes; calling it more than once is harmless.
func (u *uploadTokens) begin(secret, editID string) (end func(), ok bool) {
	if !strings.HasPrefix(secret, ids.UploadTokenPrefix) {
		return nil, false
	}
	key := hashUploadToken(secret)
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.now()
	t, found := u.m[key]
	if !found {
		return nil, false
	}
	if !t.live(now) {
		if t.inflight == 0 {
			delete(u.m, key)
		}
		return nil, false
	}
	if t.editID != editID {
		return nil, false
	}
	t.inflight++
	t.lastSeen = now
	var once sync.Once
	return func() {
		once.Do(func() {
			u.mu.Lock()
			defer u.mu.Unlock()
			t.inflight--
			t.lastSeen = u.now()
		})
	}, true
}

// issuer returns the account a live token was opened by ("" for none, or
// for an unknown token).
func (u *uploadTokens) issuer(secret string) string {
	account, _ := u.issuerRole(secret)
	return account
}

// issuerRole is issuer with the role the account opened the site in.
func (u *uploadTokens) issuerRole(secret string) (account, role string) {
	account, role, _ = u.openedBy(secret)
	return account, role
}

// openedBy is what opened a live token: the account and its role, or the
// edit-password hash (no role). All empty for an unknown token.
func (u *uploadTokens) openedBy(secret string) (account, role, pwHash string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if t, ok := u.m[hashUploadToken(secret)]; ok {
		return t.account, t.role, t.pwHash
	}
	return "", "", ""
}

// writeOnly reports whether secret may upload to its site and not read it. A
// token that is gone — evicted while its request runs — reads nothing either.
func (u *uploadTokens) writeOnly(secret string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	t, ok := u.m[hashUploadToken(secret)]
	return !ok || t.writeOnly
}

// revokeSite drops every token for the site viewID. A request already running
// on one completes; the next is refused.
func (u *uploadTokens) revokeSite(viewID string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for k, t := range u.m {
		if t.viewID == viewID {
			delete(u.m, k)
		}
	}
}

// pruneLocked forgets tokens that can never be used again.
func (u *uploadTokens) pruneLocked(now time.Time) {
	for k, t := range u.m {
		if t.inflight == 0 && !t.live(now) {
			delete(u.m, k)
		}
	}
}
