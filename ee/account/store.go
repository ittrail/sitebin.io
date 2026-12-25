//go:build ee

package account

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// ErrFollower is what every writing method of a store in follower mode
// answers, before it touches disk. It matches store.ErrFollower with
// errors.Is, so one check serves every store.
var ErrFollower = fmt.Errorf("account: %w", store.ErrFollower)

// Store persists accounts under the data root. Indexes (email, oauth) are
// small files containing the target account id — only the backend reads them,
// so no symlinks are needed. Safe for concurrent use.
type Store struct {
	root     string
	follower atomic.Bool // set by NewFollower or SetFollower: every writing method refuses

	mu    sync.Mutex
	locks map[string]*sync.Mutex

	observer atomic.Pointer[func(unit string, fast bool)]
}

// New opens/creates the account store rooted at dataDir.
func New(dataDir string) (*Store, error) {
	s := &Store{root: dataDir, locks: map[string]*sync.Mutex{}}
	for _, d := range []string{s.accountsDir(), s.indexDir("email"), s.indexDir("oauth"), s.indexDir("billing"), s.indexDir("token")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("init account store: %w", err)
		}
	}
	return s, nil
}

// NewFollower opens the account store over dataDir for a cluster follower:
// it creates nothing, and every writing method answers ErrFollower before it
// writes a byte. Only the replication applier changes a follower's tree.
func NewFollower(dataDir string) (*Store, error) {
	s := &Store{root: dataDir, locks: map[string]*sync.Mutex{}}
	s.follower.Store(true)
	return s, nil
}

// SetFollower turns follower mode on or off at run time (a demotion or a
// promotion). Writes already running finish.
func (s *Store) SetFollower(on bool) { s.follower.Store(on) }

// Follower reports whether the store refuses writes.
func (s *Store) Follower() bool { return s.follower.Load() }

// writable is nil on a writer and ErrFollower on a follower.
func (s *Store) writable() error {
	if s.follower.Load() {
		return ErrFollower
	}
	return nil
}

// OnChange sets the change observer, or none with nil: it is told which unit
// each write touched (account/<id>, account-index/<kind>/<key>), so a
// follower knows what to fetch. Call it before the first write. The observer
// is called on the write path and must neither block nor take a store lock.
// A failed write marks too, which costs a follower one needless fetch.
func (s *Store) OnChange(fn func(unit string, fast bool)) {
	if fn == nil {
		s.observer.Store(nil)
		return
	}
	s.observer.Store(&fn)
}

func (s *Store) mark(unit string) {
	if p := s.observer.Load(); p != nil {
		(*p)(unit, true)
	}
}

func (s *Store) markAccount(id string) { s.mark(units.AccountName(id)) }

// markedLock is an account's lock whose release marks account/<id>.
type markedLock struct {
	s  *Store
	mu *sync.Mutex
	id string
}

func (l *markedLock) Lock() { l.mu.Lock() }

// Unlock releases the lock, and then marks the account.
func (l *markedLock) Unlock() {
	l.mu.Unlock()
	l.s.markAccount(l.id)
}

// WithLock runs fn while holding the account's lock, the one every writer of
// the account takes, and marks nothing: it is for code that must exclude the
// store's writers without being one (the replication of an account's unit).
// fn must not call a method of this store for the same account. It is not
// refused on a follower: it writes nothing itself.
func (s *Store) WithLock(accountID string, fn func() error) error {
	if !ids.ValidID(accountID) {
		return ErrNotFound // no lock entry for a name that is no account
	}
	l := s.lockQuiet(accountID)
	l.Lock()
	defer l.Unlock()
	return fn()
}

func (s *Store) accountsDir() string         { return filepath.Join(s.root, "accounts") }
func (s *Store) indexDir(kind string) string { return filepath.Join(s.root, "account-index", kind) }
func (s *Store) accountDir(id string) string { return filepath.Join(s.accountsDir(), id) }

func hashKey(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])
}

// lock is the account's exclusive lock for a write: its release marks the
// account's unit. Reads take lockQuiet.
func (s *Store) lock(id string) *markedLock {
	return &markedLock{s: s, mu: s.lockQuiet(id), id: id}
}

func (s *Store) lockQuiet(id string) *sync.Mutex {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.locks[id]
	if !ok {
		l = &sync.Mutex{}
		s.locks[id] = l
	}
	return l
}

// claimIndex atomically creates an index entry pointing at accountID, failing
// with taken if it already exists.
func (s *Store) claimIndex(kind, key, accountID string, taken error) error {
	p := filepath.Join(s.indexDir(kind), key)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		if os.IsExist(err) {
			return taken // nothing was written
		}
		return err
	}
	defer f.Close()
	_, err = f.WriteString(accountID)
	s.mark(units.AccountIndexName(kind, key))
	return err
}

// dropIndex removes an index entry (none is no error) and marks its unit.
func (s *Store) dropIndex(kind, key string) {
	os.Remove(filepath.Join(s.indexDir(kind), key))
	s.mark(units.AccountIndexName(kind, key))
}

func (s *Store) resolveIndex(kind, key string) (string, error) {
	b, err := os.ReadFile(filepath.Join(s.indexDir(kind), key))
	if err != nil {
		if os.IsNotExist(err) {
			return "", ErrNotFound
		}
		return "", err
	}
	return string(b), nil
}

// CreateLocal registers a local (email+password) account.
func (s *Store) CreateLocal(email, passwordHash, tier string) (*Account, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	norm, err := normalizeEmail(email)
	if err != nil {
		return nil, err
	}
	a := s.newAccount(Local, norm, tier)
	a.PasswordHash = passwordHash
	if err := s.claimIndex("email", hashKey(norm), a.ID, ErrEmailTaken); err != nil {
		return nil, err
	}
	err = s.persist(a)
	s.markAccount(a.ID)
	if err != nil {
		s.dropIndex("email", hashKey(norm))
		return nil, err
	}
	return a, nil
}

// CreateOAuth registers an account for an identity an OAuth/OIDC provider
// asserted. The email index — what makes an address resolvable and exclusive —
// is claimed ONLY when the provider says the address is verified. An
// unverified address is stored for display and nothing more: an IdP that does
// not verify emails (Keycloak, unless the realm insists) would otherwise let
// anyone register someone else's address first and lock the real owner out.
func (s *Store) CreateOAuth(provider Provider, subject, email string, emailVerified bool, tier string) (*Account, error) {
	if err := s.writable(); err != nil {
		return nil, err
	}
	norm := ""
	if email != "" {
		var err error
		if norm, err = normalizeEmail(email); err != nil {
			return nil, err
		}
	}
	a := s.newAccount(provider, norm, tier)
	a.OAuthSubject = subject
	a.EmailVerified = norm != "" && emailVerified
	claimEmail := a.EmailVerified

	oauthKey := hashKey(string(provider) + ":" + subject)
	if err := s.claimIndex("oauth", oauthKey, a.ID, ErrOAuthTaken); err != nil {
		return nil, err
	}
	if claimEmail {
		if err := s.claimIndex("email", hashKey(norm), a.ID, ErrEmailTaken); err != nil {
			s.dropIndex("oauth", oauthKey)
			return nil, err
		}
	}
	err := s.persist(a)
	s.markAccount(a.ID)
	if err != nil {
		s.dropIndex("oauth", oauthKey)
		if claimEmail {
			s.dropIndex("email", hashKey(norm))
		}
		return nil, err
	}
	return a, nil
}

// RefreshEmail brings the account's address up to what its provider says at a
// sign-in, so that an address the person gave up there stops counting as
// theirs here, and is free for whoever holds it now. The index moves with it,
// under the account's lock: the new address is claimed only when the provider
// says it is verified, as at the first sign-in. While another account that
// proved the address holds it, it counts as unverified here. One that never
// proved it keeps the index, its way in, and takes nothing from the proof.
// Either way the next sign-in tries again to claim it. A sign-in that names no
// address, or the known one without calling it verified, changes nothing.
func (s *Store) RefreshEmail(a *Account, email string, verified bool) error {
	if email == "" {
		return nil
	}
	norm, err := normalizeEmail(email)
	if err != nil {
		return err
	}
	if norm == a.Email && !verified {
		return nil
	}
	if norm == a.Email && a.EmailVerified {
		if id, err := s.resolveIndex("email", hashKey(norm)); err == nil && id == a.ID {
			return nil
		}
	}
	if err := s.writable(); err != nil {
		return err
	}
	l := s.lock(a.ID)
	l.Lock()
	defer l.Unlock()
	cur, err := s.ByID(a.ID)
	if err != nil {
		return err
	}
	holds := func(email string) (bool, error) {
		id, err := s.resolveIndex("email", hashKey(email))
		return err == nil && id == a.ID, err
	}
	claimed := false
	if verified {
		err := s.claimIndex("email", hashKey(norm), a.ID, ErrEmailTaken)
		if claimed = err == nil; errors.Is(err, ErrEmailTaken) {
			var other *Account
			if other, err = s.ByEmail(norm); err == nil {
				verified = other.ID == a.ID || !other.EmailVerified
			}
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
	}
	old := cur.Email
	if !claimed && old == norm && cur.EmailVerified == verified {
		*a = *cur
		return nil
	}
	cur.Email, cur.EmailVerified, cur.UpdatedAt = norm, verified, time.Now().UTC()
	if err := s.persist(cur); err != nil {
		if claimed {
			s.dropIndex("email", hashKey(norm))
		}
		return err
	}
	if held, _ := holds(old); held && old != norm {
		s.dropIndex("email", hashKey(old))
	}
	*a = *cur
	return nil
}

func (s *Store) newAccount(p Provider, email, tier string) *Account {
	now := time.Now().UTC()
	return &Account{
		ID:        ids.New(),
		Provider:  p,
		Email:     email,
		Tier:      tier,
		CreatedAt: now,
		UpdatedAt: now,
	}
}

// ByID loads an account by id.
func (s *Store) ByID(id string) (*Account, error) {
	if id == "" || !ids.ValidID(id) {
		return nil, ErrNotFound
	}
	b, err := readFile(filepath.Join(s.accountDir(id), "account.json"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	var a Account
	if err := json.Unmarshal(b, &a); err != nil {
		return nil, fmt.Errorf("parse account %s: %w", id, err)
	}
	return &a, nil
}

// ByEmail loads an account by its (normalized) email.
func (s *Store) ByEmail(email string) (*Account, error) {
	norm, err := normalizeEmail(email)
	if err != nil {
		return nil, ErrNotFound
	}
	id, err := s.resolveIndex("email", hashKey(norm))
	if err != nil {
		return nil, err
	}
	return s.ByID(id)
}

// ByOAuth loads an account by provider + subject.
func (s *Store) ByOAuth(provider Provider, subject string) (*Account, error) {
	id, err := s.resolveIndex("oauth", hashKey(string(provider)+":"+subject))
	if err != nil {
		return nil, err
	}
	return s.ByID(id)
}

// Update atomically mutates an account under its lock.
func (s *Store) Update(a *Account, mutate func(*Account) error) error {
	if err := s.writable(); err != nil {
		return err
	}
	l := s.lock(a.ID)
	l.Lock()
	defer l.Unlock()

	cur, err := s.ByID(a.ID)
	if err != nil {
		return err
	}
	if err := mutate(cur); err != nil {
		return err
	}
	cur.UpdatedAt = time.Now().UTC()
	if err := s.persist(cur); err != nil {
		return err
	}
	*a = *cur
	return nil
}

// persist writes account.json atomically.
func (s *Store) persist(a *Account) error {
	dir := s.accountDir(a.ID)
	if err := os.MkdirAll(filepath.Join(dir, "sites"), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(a, "", "  ")
	if err != nil {
		return err
	}
	tmp := filepath.Join(dir, "account.json.tmp")
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return replaceFile(tmp, filepath.Join(dir, "account.json"))
}

// LinkSite records that the account owns viewID (a marker file named by the id).
func (s *Store) LinkSite(a *Account, viewID string) error {
	if err := s.writable(); err != nil {
		return err
	}
	if !ids.ValidID(viewID) {
		return fmt.Errorf("invalid site id")
	}
	l := s.lock(a.ID)
	l.Lock()
	defer l.Unlock()
	path := filepath.Join(s.accountDir(a.ID), "sites", viewID)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	// The marker's age is how the background reconciliation tells a stray
	// marker from one whose site is being handed over right now (the
	// recipient's marker is linked BEFORE meta.json changes owner), so a
	// re-link makes an old marker young again.
	now := time.Now()
	return os.Chtimes(path, now, now)
}

// SiteMarker is an ownership marker and when it was last linked.
type SiteMarker struct {
	Site string
	At   time.Time
}

// SiteMarkers lists the account's ownership markers with their ages. Like
// ListSiteIDs, a marker proves nothing by itself.
func (s *Store) SiteMarkers(a *Account) ([]SiteMarker, error) {
	entries, err := os.ReadDir(filepath.Join(s.accountDir(a.ID), "sites"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]SiteMarker, 0, len(entries))
	for _, e := range entries {
		if !ids.ValidID(e.Name()) {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		out = append(out, SiteMarker{Site: e.Name(), At: fi.ModTime()})
	}
	return out, nil
}

// UnlinkSite removes the ownership marker (no error if already gone).
func (s *Store) UnlinkSite(a *Account, viewID string) error {
	if err := s.writable(); err != nil {
		return err
	}
	if !ids.ValidID(viewID) {
		return fmt.Errorf("invalid site id")
	}
	err := os.Remove(filepath.Join(s.accountDir(a.ID), "sites", viewID))
	s.markAccount(a.ID) // this one takes no lock
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// LinkBilling records a provider customer → account mapping so future webhooks
// (which carry only the customer id) resolve to this account.
func (s *Store) LinkBilling(a *Account, provider, customer string) error {
	if err := s.writable(); err != nil {
		return err
	}
	if customer == "" {
		return nil
	}
	key := hashKey(provider + ":" + customer)
	err := os.WriteFile(filepath.Join(s.indexDir("billing"), key), []byte(a.ID), 0o644)
	s.mark(units.AccountIndexName("billing", key))
	return err
}

// ByBilling resolves an account by provider + customer id.
func (s *Store) ByBilling(provider, customer string) (*Account, error) {
	id, err := s.resolveIndex("billing", hashKey(provider+":"+customer))
	if err != nil {
		return nil, err
	}
	return s.ByID(id)
}

// ListSiteIDs returns the view ids of the sites this account owns.
func (s *Store) ListSiteIDs(a *Account) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.accountDir(a.ID), "sites"))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		if ids.ValidID(e.Name()) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// Delete removes the account, its index entries, and (via deleteSite) each
// owned site. deleteSite may be nil to leave sites ownerless. The account
// stays while one of its sites does: also for a site that is deleted and not
// gone yet (ext.ErrSiteRemains, which the error then is).
func (s *Store) Delete(a *Account, deleteSite func(viewID string) error) error {
	if err := s.writable(); err != nil {
		return err
	}
	l := s.lock(a.ID)
	l.Lock()
	defer l.Unlock()

	siteIDs, err := s.ListSiteIDs(a)
	if err != nil {
		// An account whose sites cannot be listed may own some: erased
		// around them, nobody would know whose they are.
		return fmt.Errorf("list the account's sites: %w", err)
	}
	if deleteSite != nil {
		var remains []error
		for _, vid := range siteIDs {
			err := deleteSite(vid)
			if errors.Is(err, ext.ErrSiteRemains) {
				// Deleted, but not gone yet: the others go all the same, and
				// the account when nothing is left.
				remains = append(remains, fmt.Errorf("site %s: %w", vid, err))
				continue
			}
			if err != nil {
				return fmt.Errorf("delete owned site %s: %w", vid, err)
			}
		}
		if len(remains) > 0 {
			return errors.Join(remains...)
		}
	}
	// remove indexes. The email entry, if this account holds it: an
	// unverified OAuth address never claimed one, and the entry that exists
	// for that address may belong to the person who actually owns it.
	if a.Email != "" {
		if id, err := s.resolveIndex("email", hashKey(a.Email)); err == nil && id == a.ID {
			s.dropIndex("email", hashKey(a.Email))
		}
	}
	if a.OAuthSubject != "" {
		s.dropIndex("oauth", hashKey(string(a.Provider)+":"+a.OAuthSubject))
	}
	if a.Billing != nil && a.Billing.Customer != "" {
		s.dropIndex("billing", hashKey(a.Billing.Provider+":"+a.Billing.Customer))
	}
	if err := os.RemoveAll(s.accountDir(a.ID)); err != nil {
		return err
	}
	// The token index. Its entries are keyed by a hash nobody can reverse and
	// point at "<account>:<token>", and every one of this account's is dead
	// already — ByToken stats the record, and the records went with the
	// directory above. They are removed anyway: an erased account must leave
	// no row naming it, dead or not, and DeleteToken's reason for leaving one
	// behind (it holds no secret and revokes on its own) is not a reason to
	// keep it after the account itself is gone.
	s.dropTokenIndex(a.ID)
	s.mu.Lock()
	delete(s.locks, a.ID)
	s.mu.Unlock()
	return nil
}

// dropTokenIndex removes every token-index entry that points at accountID.
// Best effort: a stale entry authenticates nothing, so a failure here is not
// worth failing the deletion that already happened.
func (s *Store) dropTokenIndex(accountID string) {
	dir := s.indexDir("token")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	prefix := accountID + ":"
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if len(b) > len(prefix) && string(b[:len(prefix)]) == prefix {
			s.dropIndex("token", e.Name())
		}
	}
}
