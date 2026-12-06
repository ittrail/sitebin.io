package sitebinstorage

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/certmagic"
	"go.uber.org/zap"
)

// tokenHeader carries the storage token on every request to the backend:
// the core's storageTokenHeader.
const tokenHeader = "X-Sitebin-Storage-Token"

// storagePath is where the backend answers the protocol: the core's
// storagePath, the operation follows it.
const storagePath = "/internal/storage/"

const (
	// defaultRefreshEvery: a held lock's lease (10 s on the writer) is
	// refreshed this often until its Unlock.
	defaultRefreshEvery = 5 * time.Second
	// defaultPollEvery: a Lock asks again this often while the lock is
	// held elsewhere or the writer cannot be reached.
	defaultPollEvery = time.Second
	// lockUnavailableMax: a Lock whose every answer for this long was 503
	// (the writer cannot be reached) gives up, so its caller (certmagic
	// retries an obtain or a renewal on its own schedule) is not held for as
	// long as the writer stays gone. A lock held elsewhere is waited for.
	lockUnavailableMax = 60 * time.Second
	// defaultReadThroughTimeout bounds a read the node's copy cannot
	// answer.
	defaultReadThroughTimeout = 2 * time.Second
	// callTimeout bounds a store, delete, lock or unlock call: longer than
	// a follower's relay gives the writer (30 s), so the module meets the
	// relay's 503 rather than its own timeout.
	callTimeout = 40 * time.Second
	// dialTimeout bounds a connection to the backend.
	dialTimeout = 5 * time.Second
	// maxValue is the protocol's largest value.
	maxValue = 4 << 20
	// maxAnswer bounds any other answer's body.
	maxAnswer = 64 << 10
)

// The protocol's limits on a key (units.ValidCaddyKey) and a lock name
// (certstore's validName).
const (
	keyMax  = 1024
	segMax  = 255
	nameMax = 255
)

// challengeSegment marks an ACME challenge token's key: the writer's copy
// is the only current one.
const challengeSegment = "challenge_tokens"

// pkiFolder holds Caddy's local CAs (its pki app keeps each one's root and
// intermediate below pki/authorities/<id>/).
const pkiFolder = "pki"

// codeLocked is the protocol's 409 for a lock another holder has.
const codeLocked = "LOCKED"

var (
	errBadKey   = errors.New("sitebin storage: not a storage key")
	errTooLarge = errors.New("sitebin storage: a value is at most 4 MiB")
	errNotHeld  = errors.New("sitebin storage: unlock: this process does not hold that lock")
	errLockLost = errors.New("sitebin storage: unlock: the lock was lost (its lease ran out before the unlock)")
	// errWriterUnavailable: a Lock answered 503 for lockUnavailableMax.
	errWriterUnavailable = fmt.Errorf("sitebin storage: the writer was unavailable for %ds", lockUnavailableMax/time.Second)
)

func init() { caddy.RegisterModule(Storage{}) }

// Storage is the caddy.storage.sitebin module: Caddy's storage on a cluster
// node. See the package documentation.
type Storage struct {
	Root    string `json:"root,omitempty"`    // <data>/caddy
	Backend string `json:"backend,omitempty"` // http://127.0.0.1:9000 or http://[::1]:9000 only
	Token   string `json:"token,omitempty"`   // a runtime placeholder ({env.SITEBIN_STORAGE_TOKEN}), resolved at Provision
	// tests set these; zero means the default (nil: the real clock):
	refreshEvery, pollEvery, readThroughTimeout time.Duration
	now                                         func() time.Time

	st *store // made at Provision; it alone holds the resolved token
}

var (
	_ caddy.Provisioner      = (*Storage)(nil)
	_ caddy.Validator        = (*Storage)(nil)
	_ caddy.StorageConverter = (*Storage)(nil)
	_ certmagic.Storage      = (*store)(nil)
)

// CaddyModule returns the module's information.
func (Storage) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "caddy.storage.sitebin",
		New: func() caddy.Module { return new(Storage) },
	}
}

// Provision resolves the token's placeholder (Token itself keeps it) and
// makes the storage. An empty token is an error: the backend refuses every
// request without one.
func (s *Storage) Provision(ctx caddy.Context) error {
	token := caddy.NewReplacer().ReplaceAll(s.Token, "")
	if token == "" {
		return errors.New("sitebin storage: the token is empty (is SITEBIN_STORAGE_TOKEN set?)")
	}
	now := s.now
	if now == nil {
		now = time.Now
	}
	s.st = &store{
		root:         s.Root,
		backend:      s.Backend,
		token:        token,
		refreshEvery: or(s.refreshEvery, defaultRefreshEvery),
		pollEvery:    or(s.pollEvery, defaultPollEvery),
		readThrough:  or(s.readThroughTimeout, defaultReadThroughTimeout),
		now:          now,
		client:       newClient(),
		log:          ctx.Logger(),
		held:         map[string]*hold{},
	}
	return nil
}

func or(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

// Validate checks that Root is absolute and Backend is plain HTTP to a
// loopback address.
func (s *Storage) Validate() error {
	if err := checkRoot(s.Root); err != nil {
		return err
	}
	return checkBackend(s.Backend)
}

// checkRoot accepts an absolute path, and on Windows dev hosts one with a
// leading "/" too, as the generated Caddyfile writes it.
func checkRoot(root string) error {
	if root == "" {
		return errors.New("sitebin storage: no root")
	}
	if !filepath.IsAbs(root) && !(runtime.GOOS == "windows" && strings.HasPrefix(root, "/")) {
		return fmt.Errorf("sitebin storage: the root %q is not absolute", root)
	}
	return nil
}

var (
	loopback4 = netip.MustParseAddr("127.0.0.1")
	loopback6 = netip.IPv6Loopback()
)

// checkBackend accepts http://127.0.0.1:<port> and http://[::1]:<port>,
// nothing more: the token goes nowhere else.
func checkBackend(backend string) error {
	bad := fmt.Errorf("sitebin storage: the backend %q is not http://127.0.0.1:<port> or http://[::1]:<port>", backend)
	u, err := url.Parse(backend)
	if err != nil || u.Scheme != "http" || u.User != nil || u.Opaque != "" || u.Path != "" ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return bad
	}
	ip, err := netip.ParseAddr(u.Hostname())
	if err != nil || (ip != loopback4 && ip != loopback6) {
		return bad
	}
	if port, err := strconv.ParseUint(u.Port(), 10, 16); err != nil || port == 0 {
		return bad
	}
	return nil
}

// CertMagicStorage returns the storage Provision made.
func (s *Storage) CertMagicStorage() (certmagic.Storage, error) {
	if s.st == nil {
		return nil, errors.New("sitebin storage: not provisioned")
	}
	return s.st, nil
}

// newClient talks to the backend only: no proxy (the token never leaves
// the host) and no redirect (the token never goes anywhere it was not
// sent).
func newClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			Proxy:               nil,
			DialContext:         (&net.Dialer{Timeout: dialTimeout}).DialContext,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     90 * time.Second,
			DisableCompression:  true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// store is the certmagic.Storage: reads from the node's copy below root,
// writes and locks through the backend.
type store struct {
	root, backend string
	token         string // never logged, never in an error, never on disk
	refreshEvery  time.Duration
	pollEvery     time.Duration
	readThrough   time.Duration
	now           func() time.Time // the clock a Lock times the writer's unavailability by
	client        *http.Client
	log           *zap.Logger

	mu   sync.Mutex
	held map[string]*hold // by the lock name sent: at most one per name
}

// hold is this process's claim on one lock name, from the moment a Lock
// takes it here until its Unlock, or the Lock's failure, gives it up. There
// is at most one per name, so a second Lock of a name in this process waits
// for the first's Unlock before it asks the backend, and an
// Unlock always sends its own token. It is granted once token is set.
type hold struct {
	free  chan struct{} // closed when the claim is given up
	scope scope         // the keys it makes fresh once granted, from certmagic's name

	// Under the store's mu:
	token     string             // the backend's grant; "" until granted
	unlocking bool               // an Unlock has taken the hold
	cancel    context.CancelFunc // ends the refreshing, once granted
	done      chan struct{}      // closed when the refreshing has ended, once granted
}

// String names the storage by its root, never its token: certmagic and
// Caddy log a storage by it.
func (st *store) String() string { return "sitebin storage: " + st.root }

// GoString is String, so %#v never prints the token either.
func (st *store) GoString() string { return st.String() }

// --- reads ----------------------------------------------------------------------------------

// fresh reports whether a read of key must ask the backend, whatever the
// node's copy holds: a challenge token's, and a key a lock this storage
// holds guards, because certmagic decides under a
// lock whether work is still needed (renew, obtain, clean), and the node's
// copy may lag the writer's. Every other read, a handshake's, stays with
// the node's copy.
func (st *store) fresh(key string) bool {
	return isChallenge(key) || st.guarded(key)
}

// scope is the keys a held lock makes fresh: every key, or one kind of
// folder (and everything below it) under any issuer.
type scope struct {
	all  bool
	kind string // scopeSite or scopeAccount
	name string // scopeSite: the site folder's name
}

// The scoped kinds of folder, as certmagic v0.25.6 lays them out.
const (
	scopeSite    = "site"    // one site's: certificates/<issuer>/<site>/ (StorageKeys.CertsSitePrefix)
	scopeAccount = "account" // every account's: acme/<issuer>/users/ (ACMEIssuer.storageKeyUsersPrefix)
)

// The lock names of certmagic v0.25.6 that guard less than every key.
const (
	lockIssueCert       = "issue_cert_"           // config.go lockKey(certIssueLockOp, name): obtain, renew; then the domain
	lockRegisterAccount = "register_acme_account" // account.go accountRegLockKey; "_" and the primary contact when it has one
)

// scopeOf is what the lock certmagic named name guards, from the name as
// certmagic passed it, never the name sent:
//
//   - issue_cert_<d>: the site folder StorageKeys.Safe(d) under every issuer,
//     where certmagic keeps d's certificate, key and metadata;
//   - register_acme_account and register_acme_account_<e>: every account
//     folder under every issuer, whatever the contact: an account with a
//     configured key, or with no contact, is found by its key among all of
//     them, and no handshake reads an account;
//   - anything else, and an issue_cert_ name whose folder name would be
//     empty: every key. That covers storage_clean (CleanStorage), ari_<id>
//     (ARI updates), Caddy v2.11.9's stek_check (distributed STEK),
//     ech_rotation and ech_publish (ECH), and any name a later version adds.
func scopeOf(name string) scope {
	if d, ok := strings.CutPrefix(name, lockIssueCert); ok {
		return folderScope(scopeSite, d)
	}
	if name == lockRegisterAccount || strings.HasPrefix(name, lockRegisterAccount+"_") {
		return scope{kind: scopeAccount}
	}
	return scope{all: true}
}

// folderScope is the folder of kind certmagic names Safe(s), or every key
// when that name is empty or no segment.
func folderScope(kind, s string) scope {
	name := certmagic.StorageKeys.Safe(s)
	if name == "" || name == "." {
		return scope{all: true}
	}
	return scope{kind: kind, name: name}
}

// covers reports whether key is in the scope: the folder itself or below.
func (sc scope) covers(key string) bool {
	if sc.all {
		return true
	}
	segs := strings.Split(key, "/")
	switch sc.kind {
	case scopeSite: // certificates/<issuer>/<site>[/...]
		return len(segs) >= 3 && segs[0] == "certificates" && segs[2] == sc.name
	case scopeAccount: // acme/<issuer>/users[/...]
		return len(segs) >= 3 && segs[0] == "acme" && segs[2] == "users"
	}
	return true
}

// Load reads key from the node's copy. A key the copy lacks is asked of the
// backend; so is a key a lock this storage holds guards, and a challenge
// token always. See readFailed for a read-through the backend did not
// answer.
func (st *store) Load(ctx context.Context, key string) ([]byte, error) {
	if !validKey(key) {
		return nil, errBadKey
	}
	fresh := st.fresh(key)
	if !fresh {
		b, err := st.loadLocal(key)
		if !errors.Is(err, fs.ErrNotExist) {
			return b, err
		}
	}
	a, err := st.call(ctx, http.MethodGet, "load", url.Values{"key": {key}}, nil, st.readThrough)
	switch {
	case err == nil && a.status == http.StatusOK:
		return a.body, nil
	case err == nil && a.status == http.StatusNotFound:
		return nil, fs.ErrNotExist
	}
	return nil, readFailed(fresh || pkiKey(key), "load", a, err)
}

// Stat is what is at key in the node's copy. A key the copy lacks is asked
// of the backend; so is a key a lock this storage holds guards, and a
// challenge token always. See readFailed for a read-through the backend did
// not answer.
func (st *store) Stat(ctx context.Context, key string) (certmagic.KeyInfo, error) {
	if !validKey(key) {
		return certmagic.KeyInfo{}, errBadKey
	}
	fresh := st.fresh(key)
	if !fresh {
		info, err := st.statLocal(key)
		if !errors.Is(err, fs.ErrNotExist) {
			return info, err
		}
	}
	a, err := st.call(ctx, http.MethodGet, "stat", url.Values{"key": {key}}, nil, st.readThrough)
	switch {
	case err == nil && a.status == http.StatusOK:
		var v struct {
			Modified string `json:"modified"`
			Size     *int64 `json:"size"`
			Terminal bool   `json:"terminal"`
		}
		if json.Unmarshal(a.body, &v) != nil {
			return certmagic.KeyInfo{}, readFailed(fresh || pkiKey(key), "stat", a, errors.New("the backend's answer is no stat"))
		}
		info := certmagic.KeyInfo{Key: key, IsTerminal: v.Terminal}
		info.Modified, _ = time.Parse(time.RFC3339Nano, v.Modified) // optional to certmagic
		if v.Size != nil {
			info.Size = *v.Size
		}
		return info, nil
	case err == nil && a.status == http.StatusNotFound:
		return certmagic.KeyInfo{}, fs.ErrNotExist
	}
	return certmagic.KeyInfo{}, readFailed(fresh || pkiKey(key), "stat", a, err)
}

// Exists is whether Stat finds key, as FileStorage's: anything but "not
// there" is there, so a fresh read, or one below pki/, that the backend did
// not answer is there.
func (st *store) Exists(ctx context.Context, key string) bool {
	if !validKey(key) {
		return false
	}
	_, err := st.Stat(ctx, key)
	return !errors.Is(err, fs.ErrNotExist)
}

// readFailed is a read-through the backend did not answer. A strict one's
// is an error, never "not there" and never the node's copy:
//
//   - a fresh read's: a challenge token another node is solving would fail,
//     and under a lock certmagic would act on a copy that may be stale
//     (obtain again, or clean away the writer's renewed certificate);
//   - a read below pki/, Caddy's local CA, which the node's copy lacks: a
//     node that took the cluster's CA for missing would make one of its
//     own, and its store could replace the cluster's. Caddy's pki app fails
//     instead, until the writer answers.
//
// For any other key the node merely lacks, it is not there.
func readFailed(strict bool, op string, a answer, err error) error {
	if strict {
		return failure(op+" read through", a, err)
	}
	return fmt.Errorf("%w (%v)", fs.ErrNotExist, failure(op+" read through", a, err))
}

// pkiKey reports whether key is pki/ or below it: Caddy's local CA.
func pkiKey(key string) bool { return under(key, pkiFolder) }

// List lists prefix in the node's copy only, as FileStorage does: every
// entry below it (folders included), one level or all of them. Names that
// are no key (the Caddyfile, locks/, a store's temp) are left out. A
// missing prefix is fs.ErrNotExist; "" is the whole copy.
func (st *store) List(ctx context.Context, prefix string, recursive bool) ([]string, error) {
	start := "."
	if prefix != "" {
		if !validKey(prefix) {
			return nil, errBadKey
		}
		start = prefix
	}
	r, err := os.OpenRoot(st.root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var keys []string
	err = fs.WalkDir(r.FS(), start, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == start {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !validKey(p) {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		keys = append(keys, p)
		if !recursive && d.IsDir() {
			return fs.SkipDir
		}
		return nil
	})
	return keys, err
}

// loadLocal and statLocal read the node's copy, inside root.
func (st *store) loadLocal(key string) ([]byte, error) {
	r, err := os.OpenRoot(st.root)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return r.ReadFile(filepath.FromSlash(key))
}

func (st *store) statLocal(key string) (certmagic.KeyInfo, error) {
	r, err := os.OpenRoot(st.root)
	if err != nil {
		return certmagic.KeyInfo{}, err
	}
	defer r.Close()
	fi, err := r.Stat(filepath.FromSlash(key))
	if err != nil {
		return certmagic.KeyInfo{}, err
	}
	return certmagic.KeyInfo{Key: key, Modified: fi.ModTime(), Size: fi.Size(), IsTerminal: !fi.IsDir()}, nil
}

// --- writes -----------------------------------------------------------------------------------

// Store sends value to the backend. A failure is an error, and certmagic
// tries again; nothing is written on this node, whose copy changes only by
// replication.
func (st *store) Store(ctx context.Context, key string, value []byte) error {
	if !validKey(key) {
		return errBadKey
	}
	if len(value) > maxValue {
		return errTooLarge
	}
	if value == nil {
		value = []byte{}
	}
	a, err := st.call(ctx, http.MethodPut, "store", url.Values{"key": {key}}, value, callTimeout)
	if err == nil && a.status == http.StatusNoContent {
		return nil
	}
	return failure("store", a, err)
}

// Delete asks the backend to remove key's whole tree. A failure is an
// error, and nothing is removed on this node.
func (st *store) Delete(ctx context.Context, key string) error {
	if !validKey(key) {
		return errBadKey
	}
	a, err := st.call(ctx, http.MethodPost, "delete", url.Values{"key": {key}}, nil, callTimeout)
	if err == nil && a.status == http.StatusNoContent {
		return nil
	}
	return failure("delete", a, err)
}

// --- locks ------------------------------------------------------------------------------------

// Lock takes name for this process first: while an earlier Lock of the
// same name here has not been unlocked, it waits for that Unlock, and asks
// the backend nothing. It then asks the backend every
// pollEvery while another holder has the name (409 LOCKED) or the writer
// cannot be reached (503), until it is granted or ctx ends; 503 answers
// for lockUnavailableMax in a row fail it (errWriterUnavailable). The
// granted lease is refreshed until Unlock. A backend that does not answer
// at all fails the Lock at once.
func (st *store) Lock(ctx context.Context, name string) error {
	wire := lockName(name)
	h, err := st.claim(ctx, wire, scopeOf(name))
	if err != nil {
		return fmt.Errorf("sitebin storage: lock: %w", err)
	}
	token, err := st.acquire(ctx, wire)
	if err != nil {
		st.release(wire, h)
		return err
	}
	st.grant(wire, h, token)
	return nil
}

// claim takes wire for this process once no earlier hold of this process
// has it, or fails when ctx ends first. Its hold guards sc once granted.
func (st *store) claim(ctx context.Context, wire string, sc scope) (*hold, error) {
	h := &hold{free: make(chan struct{}), scope: sc}
	for {
		st.mu.Lock()
		prev := st.held[wire]
		if prev == nil {
			st.held[wire] = h
			st.mu.Unlock()
			return h, nil
		}
		st.mu.Unlock()
		select {
		case <-prev.free:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// release gives h's claim on wire up, for the next Lock of it here.
func (st *store) release(wire string, h *hold) {
	st.mu.Lock()
	if st.held[wire] == h {
		delete(st.held, wire)
	}
	st.mu.Unlock()
	close(h.free)
}

// acquire asks the backend for wire until it is granted (its token) or the
// Lock fails. Only 503 answers in a row make the streak that fails it after
// lockUnavailableMax, timed by the store's clock from the first of them: a
// LOCKED answer says the writer answers, and starts the streak again.
func (st *store) acquire(ctx context.Context, wire string) (string, error) {
	var unavailableSince time.Time // the first 503 of the current streak; zero when there is none
	for {
		a, err := st.call(ctx, http.MethodPost, "lock", url.Values{"name": {wire}}, nil, callTimeout)
		if err != nil {
			if ctx.Err() != nil {
				return "", fmt.Errorf("sitebin storage: lock: %w", ctx.Err())
			}
			return "", failure("lock", a, err)
		}
		switch {
		case a.status == http.StatusOK:
			var v struct {
				Token string `json:"token"`
			}
			if json.Unmarshal(a.body, &v) != nil || v.Token == "" {
				return "", errors.New("sitebin storage: lock: the backend's grant carries no token")
			}
			return v.Token, nil
		case a.status == http.StatusConflict && a.code == codeLocked:
			// Held elsewhere: ask again, however long that takes.
			unavailableSince = time.Time{}
		case a.status == http.StatusServiceUnavailable:
			// The writer cannot be reached: ask again, up to the bound.
			now := st.now()
			if unavailableSince.IsZero() {
				unavailableSince = now
			} else if now.Sub(unavailableSince) >= lockUnavailableMax {
				return "", errWriterUnavailable
			}
		default:
			return "", failure("lock", a, nil)
		}
		t := time.NewTimer(st.pollEvery)
		select {
		case <-ctx.Done():
			t.Stop()
			return "", fmt.Errorf("sitebin storage: lock: %w", ctx.Err())
		case <-t.C:
		}
	}
}

// grant records the backend's token on h and starts refreshing the lease.
func (st *store) grant(wire string, h *hold, token string) {
	ctx, cancel := context.WithCancel(context.Background())
	st.mu.Lock()
	h.token, h.cancel, h.done = token, cancel, make(chan struct{})
	st.mu.Unlock()
	go st.refresh(ctx, wire, h)
}

// guarded reports whether a lock this storage holds, granted and not yet
// given up, guards key.
func (st *store) guarded(key string) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	for _, h := range st.held {
		if h.token != "" && h.scope.covers(key) {
			return true
		}
	}
	return false
}

// refresh runs h's lease every refreshEvery until ctx ends (Unlock) or the
// backend says the lease is gone. A refresh gets half the interval to be
// answered, and one that is not answered, or answered 503, is tried again a
// poll later, not a whole interval later: the writer's lease is only twice
// the interval.
func (st *store) refresh(ctx context.Context, wire string, h *hold) {
	defer close(h.done)
	wait := st.refreshEvery
	for {
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-t.C:
		}
		a, err := st.call(ctx, http.MethodPost, "refresh", url.Values{"name": {wire}, "token": {h.token}}, nil, st.refreshEvery/2)
		switch {
		case err == nil && a.status == http.StatusNoContent:
			wait = st.refreshEvery
		case err == nil && a.status == http.StatusConflict:
			st.log.Warn("a lock's lease ran out before its unlock; another holder may have it")
			return
		default:
			wait = min(st.pollEvery, st.refreshEvery)
		}
	}
}

// Unlock ends the refreshing and frees the lock at the backend with this
// hold's own token, then lets the next Lock of the name here go on. A 409
// says the lease was lost before (errLockLost); the lock of whoever holds
// the name now, another node or (after this Unlock) this process again, is
// never freed by it.
func (st *store) Unlock(ctx context.Context, name string) error {
	wire := lockName(name)
	st.mu.Lock()
	h := st.held[wire]
	if h == nil || h.token == "" || h.unlocking {
		st.mu.Unlock()
		return errNotHeld
	}
	h.unlocking = true
	st.mu.Unlock()
	defer st.release(wire, h)
	h.cancel()
	<-h.done
	a, err := st.call(ctx, http.MethodPost, "unlock", url.Values{"name": {wire}, "token": {h.token}}, nil, callTimeout)
	switch {
	case err == nil && a.status == http.StatusNoContent:
		return nil
	case err == nil && a.status == http.StatusConflict:
		return errLockLost
	}
	return failure("unlock", a, err)
}

// lockName is the name sent for certmagic's lock name: the name FileStorage
// gives its lock file (certmagic.StorageKeys.Safe), when the protocol
// accepts it, else "h-" and the name's SHA-256 in hex. The same name maps
// the same way on every node, so nodes exclude each other.
func lockName(name string) string {
	if safe := certmagic.StorageKeys.Safe(name); validLockName(safe) {
		return safe
	}
	sum := sha256.Sum256([]byte(name))
	return "h-" + hex.EncodeToString(sum[:])
}

// validLockName is the protocol's rule: 1 to 255 bytes of 0x21-0x7e,
// without "/".
func validLockName(name string) bool {
	if len(name) < 1 || len(name) > nameMax {
		return false
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; c <= ' ' || c > '~' || c == '/' {
			return false
		}
	}
	return true
}

// --- keys -----------------------------------------------------------------------------------

// tempSegment is the writer's temp, a whole segment.
var tempSegment = regexp.MustCompile(`^\.sitebin-tmp-[0-9a-f]{16}$`)

// validKey is units.ValidCaddyKey's rule, restated (this module imports
// nothing from the main one; testdata/keys.json holds both to it): 1 to
// 1024 bytes of "/"-separated segments, each 1 to 255 bytes, neither "."
// nor ".." nor the writer's temp segment, every byte printable ASCII other
// than "\" and the space; and neither the Caddyfile nor locks/ nor anything
// below either.
func validKey(key string) bool {
	if len(key) < 1 || len(key) > keyMax {
		return false
	}
	for i := 0; i < len(key); i++ {
		if c := key[i]; c <= ' ' || c > '~' || c == '\\' {
			return false
		}
	}
	for _, s := range strings.Split(key, "/") {
		if len(s) < 1 || len(s) > segMax || s == "." || s == ".." || tempSegment.MatchString(s) {
			return false
		}
	}
	return !under(key, "Caddyfile") && !under(key, "locks")
}

func under(p, base string) bool { return p == base || strings.HasPrefix(p, base+"/") }

// isChallenge reports whether key has a challenge_tokens segment.
func isChallenge(key string) bool {
	for _, s := range strings.Split(key, "/") {
		if s == challengeSegment {
			return true
		}
	}
	return false
}

// --- the backend ------------------------------------------------------------------------------

// answer is the backend's: its status, its body, and the protocol's code
// on a refusal.
type answer struct {
	status int
	code   string
	body   []byte
}

// codeShape is what of a refusal's code an error may repeat.
var codeShape = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// call sends one request of the protocol, with the token, and reads the
// whole answer, within timeout (and ctx). The error never names the URL,
// which carries a lock's token in its query.
func (st *store) call(ctx context.Context, method, op string, q url.Values, body []byte, timeout time.Duration) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, st.backend+storagePath+op+"?"+q.Encode(), rd)
	if err != nil {
		return answer{}, errors.New("the request could not be made")
	}
	req.Header.Set(tokenHeader, st.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := st.client.Do(req)
	if err != nil {
		return answer{}, bare(err)
	}
	defer resp.Body.Close()
	limit := int64(maxAnswer)
	if op == "load" && resp.StatusCode == http.StatusOK {
		limit = maxValue
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return answer{}, bare(err)
	}
	if int64(len(b)) > limit {
		return answer{}, errors.New("the backend's answer is too large")
	}
	a := answer{status: resp.StatusCode, body: b}
	if resp.StatusCode >= http.StatusMultipleChoices {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(b, &e) == nil && codeShape.MatchString(e.Error) {
			a.code = e.Error
		}
	}
	return a, nil
}

// bare is a transport error without the request's URL.
func bare(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// failure is an operation that did not succeed: the transport's error, or
// the backend's status and code.
func failure(op string, a answer, err error) error {
	if err != nil {
		return fmt.Errorf("sitebin storage: %s: %w", op, err)
	}
	what := a.code
	if what == "" {
		what = http.StatusText(a.status)
	}
	return fmt.Errorf("sitebin storage: %s: the backend answered %d %s", op, a.status, what)
}
