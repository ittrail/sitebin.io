// Package store is Sitebin's database: plain directories and files under the
// data root. One folder per site (named by view id) with a meta.json, plus
// symlink index directories for edit-id and custom-domain lookups.
package store

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/internal/abuse"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/ids"
)

var (
	ErrNotFound      = errors.New("site not found")
	ErrDomainTaken   = errors.New("domain already in use")
	ErrBadDomain     = errors.New("invalid domain name")
	ErrBadPath       = errors.New("invalid file path")
	ErrTooLarge      = errors.New("site size limit exceeded")
	ErrTooManyFiles  = errors.New("file count limit exceeded")
	ErrTooManyDomain = errors.New("custom domain limit exceeded")
	// ErrBadArchive is an uploaded zip that cannot be read: not a zip at all,
	// or an entry whose data is damaged. The uploader's mistake, not ours.
	ErrBadArchive = errors.New("not a valid zip archive")
)

// maxDomainsPerSite bounds custom domains per site to prevent one site from
// forcing unbounded certificate issuance.
const maxDomainsPerSite = 20

const (
	ModeWebserver = "webserver"
	ModeViewer    = "viewer"
	// ModeContainer runs the project's sitebin-container-compose.yaml instead
	// of serving its files. An enterprise feature: the core only routes to it,
	// the extension runs it. See container.go.
	ModeContainer = "container"

	sitesDirName  = "sites"
	editIndexName = "edit-index"
	domainIndex   = "domain-index"
	addressIndex  = "address-index"
	rawDirName    = "_raw"
	gitDirName    = "git"

	// SPAMarker is an empty file in a webserver site's files/ that a Caddy
	// file-matcher keys on to enable index.html fallback for unknown paths.
	SPAMarker = ".sitebin-spa"

	// TrustedMarker is an empty file in a site's files/ that a Caddy
	// file-matcher keys on to SKIP the strict content-security headers.
	//
	// It marks trust, not hardening, and that polarity is deliberate: a marker
	// that was never written, was lost in a restore, or was not updated on a
	// tier change leaves the site served more strictly than intended, which is
	// an annoyance. The opposite polarity would leave a phishing site served
	// with no protection at all.
	TrustedMarker = ".sitebin-trusted"
)

// ReserveDomains adds domains that no site may claim as a custom domain. The
// instance's own view domain belongs here: without it a site could attach
// evil.<view domain> and take over an address the wildcard already answers for.
func (s *Store) ReserveDomains(domains ...string) {
	for _, d := range domains {
		d = strings.ToLower(strings.TrimSpace(d))
		if d != "" && !slices.Contains(s.reserved, d) {
			s.reserved = append(s.reserved, d)
		}
	}
}

// WriteSPAMarker creates the SPA-fallback marker in the site's files/ dir.
func (s *Store) WriteSPAMarker(site *Site) error { return s.setSPAMarker(site, true) }

// RemoveSPAMarker removes the SPA marker from files/ and _raw/ (the latter in
// case a mode switch swept it there).
func (s *Store) RemoveSPAMarker(site *Site) error { return s.setSPAMarker(site, false) }

func (s *Store) setSPAMarker(site *Site, on bool) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	return o.setSPAMarker(site, on)
}

// setSPAMarker creates or removes the SPA marker as a change of o. One that is
// not there is removed, also where _raw is a file of the site's own.
func (o *op) setSPAMarker(site *Site, on bool) error {
	return o.change(func() error {
		defer o.mark(SiteUnit(site.ViewID), true)
		marker := filepath.Join(site.FilesDir(), SPAMarker)
		if on {
			f, err := os.OpenFile(marker, os.O_CREATE|os.O_WRONLY, 0o644)
			if err != nil {
				return err
			}
			return f.Close()
		}
		var failed error
		for _, m := range []string{marker, filepath.Join(site.FilesDir(), rawDirName, SPAMarker)} {
			if err := os.Remove(m); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, syscall.ENOTDIR) {
				failed = errors.Join(failed, err)
			}
		}
		return failed
	})
}

// SetTrusted writes or removes the trust marker, so Caddy serves the site
// without (or with) the strict content-security headers. Removal also clears a
// copy under _raw/, which a viewer-mode switch can have swept there.
func (s *Store) SetTrusted(site *Site, trusted bool) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	return o.change(func() error {
		defer o.mark(SiteUnit(site.ViewID), true)
		path := filepath.Join(site.FilesDir(), TrustedMarker)
		if !trusted {
			os.Remove(path)
			os.Remove(filepath.Join(site.FilesDir(), rawDirName, TrustedMarker))
			return nil
		}
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		return f.Close()
	})
}

// Trusted reports whether the site currently carries the trust marker.
func (s *Store) Trusted(site *Site) bool {
	_, err := os.Stat(filepath.Join(site.FilesDir(), TrustedMarker))
	return err == nil
}

// Store provides all site persistence. Methods are safe for concurrent use.
type Store struct {
	root       string
	baseDomain string
	// reserved are domains no site may claim as a custom domain, because the
	// instance already serves something there. It starts as the base domain and
	// grows by ReserveDomains — a separate view domain has to be in it, or a
	// site could claim <anything>.<view domain> and shadow the view namespace.
	reserved     []string
	maxSiteBytes int64
	maxFiles     int
	// verifier proves custom-domain ownership; viewDomain is what a site's
	// view host is built from for the CNAME route. See SetDomainVerifier.
	verifier   DomainVerifier
	viewDomain string
	// operatorZones are domains the instance's operator owns; their
	// subdomains need no DNS proof, but only an operator's site may hold
	// one. isOperator answers who that is. See operatorzones.go.
	operatorZones []string
	isOperator    func(ownerAccountID string) bool
	// zones are the account zones' configuration and throttle. See zones.go.
	zones zoneState
	// certOrders limits the certificates one account has ordered. See
	// certorders.go.
	certOrders certOrders

	// reportsN caches the number of files under reports/ (-1 = not yet
	// counted), so the cap in AddReport costs one listing, not one per report.
	reportsMu sync.Mutex
	reportsN  int

	mu    sync.Mutex
	locks map[string]*unitLock // per view id
	// opened are the folders a database's rebuild opened, by view id and
	// service, until it has ended (reachFolder); by the site lock too.
	opened map[[2]string][]func(*os.Root) error
	// statsLocks guard stats.json, per view id, apart from the site lock: a
	// page view must not wait for an upload that holds the site lock. Lock
	// order where both are taken (Delete): site lock, then stats lock.
	statsLocks map[string]*unitLock
	// replacing holds the view ids with a Replacement in flight, guarded by
	// mu: one per site at a time. See BeginReplace.
	replacing map[string]bool
	// testLocks are the locks of the sites a test is being started or ended
	// on, per view id, guarded by mu. See lockTests.
	testLocks map[string]*testLock

	// gitMu guards the git write registry, apart from mu and from every site
	// lock (a push never holds one): the push running on each site, by view
	// id, and the sites a delete is removing, where none may begin. See
	// gitwrite.go.
	gitMu      sync.Mutex
	gitRunning map[string]*gitWrite
	gitBarred  map[string]error
	// gitFrozen refuses every registration: follower mode is on, or being
	// turned on. See SetFollower.
	gitFrozen bool

	// staging holds the names in tmp/ of the staged writes and replacements
	// that are open. See SweepTmp.
	staging sync.Map

	// scanner serves the abuse rules every write is scanned with, and
	// scanHook hears every decision. See guard.go.
	scanner  *abuse.Loader
	scanHook func(ScanEvent)

	// lockRetention is how long a lock keeps a site (0: forever), and
	// purgeHook hears every retention purge. See retention.go.
	lockRetention time.Duration
	purgeHook     func(LockPurge)
	// reclaimer and reclaimPaused (under mu): see reclaim.go.
	reclaimer     func(viewID, files string) bool
	reclaimPaused map[string]time.Time

	// follower is cluster follower mode: every writing method refuses. See
	// follower.go.
	follower atomic.Bool
	// bar is the write barrier every writing method passes. See barrier.go.
	bar barrier

	// observer hears which unit every write touched. See changes.go.
	observer atomic.Pointer[func(unit string, fast bool)]

	// acct is what each owned site holds, for the account storage cap. See
	// accountusage.go.
	acct accountIndex
}

// AbuseRulesFile is the instance's own abuse rules, in the data directory,
// merged with the built-in ones and reloaded when it changes.
const AbuseRulesFile = "abuse-rules.json"

// Site is a handle to one site. Meta is a snapshot; Update refreshes it.
type Site struct {
	ViewID string
	EditID string
	Meta   Meta
	dir    string
	stands func(Meta) error // see Require
}

// Require binds every later change through this handle to stands: it is asked
// under the site lock, with meta.json as it is at that moment, and its error
// refuses the change. A gate sets it to the standing it let the caller in
// with. A request may send its content long after the gate, and a transfer, a
// share that ended or a new edit password in between must count for it.
// UpdateObserved does not ask: what Sitebin observed is nobody's change.
func (s *Site) Require(stands func(Meta) error) { s.stands = stands }

// allows is what Require set, asked on m.
func (s *Site) allows(m Meta) error {
	if s.stands == nil {
		return nil
	}
	return s.stands(m)
}

func (s *Site) Dir() string      { return s.dir }
func (s *Site) FilesDir() string { return filepath.Join(s.dir, "files") }

// GitDir is the site's Git repository: a bare repository beside files/, so
// it is never served, listed, zipped, mounted or scanned as content, and it
// goes with the site folder. It exists once the first Git request made it.
// Its bytes count against the site's cap (SiteUsage).
func (s *Site) GitDir() string { return filepath.Join(s.dir, gitDirName) }

// ContentDir is where the user's own files live: files/ in webserver mode,
// files/_raw in viewer mode (files/ then holds the generated wrapper).
func (s *Site) ContentDir() string {
	if s.Meta.Mode == ModeViewer {
		return filepath.Join(s.FilesDir(), rawDirName)
	}
	return s.FilesDir()
}

// New opens (creating if needed) a store rooted at dataDir.
func New(dataDir, baseDomain string, maxSiteBytes int64, maxFiles int) (*Store, error) {
	s := newStore(dataDir, baseDomain, maxSiteBytes, maxFiles)
	for _, d := range []string{s.sitesDir(), s.editIndexDir(), s.domainIndexDir(), s.pathIndexDir(), s.addressIndexDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("init data dir: %w", err)
		}
	}
	return s, nil
}

// newStore builds the in-memory store and touches no disk.
func newStore(dataDir, baseDomain string, maxSiteBytes int64, maxFiles int) *Store {
	return &Store{
		root:         dataDir,
		baseDomain:   baseDomain,
		reserved:     []string{baseDomain},
		maxSiteBytes: maxSiteBytes,
		maxFiles:     maxFiles,
		reportsN:     -1,
		locks:        make(map[string]*unitLock),
		opened:       make(map[[2]string][]func(*os.Root) error),
		statsLocks:   make(map[string]*unitLock),
		testLocks:    make(map[string]*testLock),
		replacing:    make(map[string]bool),
		gitRunning:   make(map[string]*gitWrite),
		gitBarred:    make(map[string]error),
		scanner:      abuse.NewLoader(filepath.Join(dataDir, AbuseRulesFile)),
	}
}

func (s *Store) Root() string            { return s.root }
func (s *Store) sitesDir() string        { return filepath.Join(s.root, sitesDirName) }
func (s *Store) editIndexDir() string    { return filepath.Join(s.root, editIndexName) }
func (s *Store) domainIndexDir() string  { return filepath.Join(s.root, domainIndex) }
func (s *Store) addressIndexDir() string { return filepath.Join(s.root, addressIndex) }

// WithLock runs fn while holding the site's exclusive lock — the same lock
// used by SaveFile/Update/Delete. Callers that mutate a site's files outside
// the store's own methods (e.g. the WebDAV handler) use this to serialize
// with API writes.
//
// fn's own writes are not changes of the barrier: they are not refused
// after the freeze, and the lock's release marks them only while the
// barrier is open. So fn writes only through the store: OpenStaged and
// RenameChecked with lockHeld, and ChangeContent with lockHeld for anything
// else (a folder, a delete). Each borrows this lock, so the release marks
// whatever came.
func (s *Store) WithLock(viewID string, fn func() error) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(viewID)
	l.Lock()
	defer l.Unlock()
	return fn()
}

// ChangeContent runs fn, a change to the site's content tree made by code
// outside the store (a WebDAV folder or delete, an FTP command, the viewer
// layout), as one change of the write barrier. Once follower mode is on or
// being turned on it answers ErrFollower and fn does not run, so nothing
// changes and nothing is marked; a change that ran is marked before
// SetFollower(true) returns.
//
// lockHeld says the caller holds the site lock through WithLock: the change
// borrows that lock, as a staged write does, and its release marks the site
// (a mark follows its own lock's release). Without it, nothing of the store
// is held and the change marks the site itself.
func (s *Store) ChangeContent(site *Site, lockHeld bool, fn func() error) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	if lockHeld {
		o.borrowSite(site.ViewID)
		defer o.release(site.ViewID)
		return o.change(fn)
	}
	return o.change(func() error {
		defer s.observeSite(site.ViewID)
		return fn()
	})
}

// MakeFolder is ChangeContent for fn, which makes folders in the site's
// content and whose caller does not hold the site lock: it runs under it, and
// not on a locked site (ErrLocked). So no folder fn is in is moved meanwhile,
// which would take the rest to a depth nobody checked (CheckMove).
func (s *Store) MakeFolder(site *Site, fn func() error) error {
	return s.WithLock(site.ViewID, func() error {
		if err := s.CheckUnlocked(site); err != nil {
			return err
		}
		return s.ChangeContent(site, true, fn)
	})
}

// Create makes a new empty site and returns it with the plaintext edit
// password — the only time it is ever available.
func (s *Store) Create() (*Site, string, error) {
	o, err := s.begin()
	if err != nil {
		return nil, "", err
	}
	defer o.done()
	// A site made while the others are missing would be the only one there,
	// and theirs would pass for deleted from then on.
	if err := s.checkSites(); err != nil {
		return nil, "", err
	}
	// The password is hashed first: argon2id takes real time, and the
	// change below holds the barrier's read side.
	editID := ids.NewEditID()
	pw := ids.NewEditPassword()
	hash := auth.HashPassword(pw)
	var dir, viewID string
	var meta Meta
	err = o.change(func() error {
		for try := 0; ; try++ {
			viewID = ids.NewViewID()
			dir = filepath.Join(s.sitesDir(), viewID)
			if err := os.Mkdir(dir, 0o755); err == nil {
				break
			} else if !os.IsExist(err) || try >= 3 {
				return fmt.Errorf("create site dir: %w", err)
			}
		}
		if err := os.Mkdir(filepath.Join(dir, "files"), 0o755); err != nil {
			return fmt.Errorf("create files dir: %w", err)
		}
		now := time.Now().UTC()
		meta = Meta{
			ID:               viewID,
			EditID:           editID,
			EditPasswordHash: hash,
			Mode:             ModeWebserver,
			CustomDomains:    []string{},
			EntryFile:        "index.html",
			CreatedAt:        now,
			UpdatedAt:        now,
		}
		if err := writeMeta(dir, meta); err != nil {
			os.RemoveAll(dir)
			return err
		}
		if err := o.link(editIndexName+"/"+editID, viewID); err != nil {
			os.RemoveAll(dir)
			return fmt.Errorf("index edit id: %w", err)
		}
		// Create takes no lock, so it marks the site's unit itself.
		o.mark(SiteUnit(viewID), true)
		return nil
	})
	if err != nil {
		return nil, "", err
	}
	return &Site{ViewID: viewID, EditID: editID, Meta: meta, dir: dir}, pw, nil
}

// SetEditPassword generates a fresh edit password for the site, stores its
// hash, and returns the plaintext once. Used by the enterprise dashboard's
// "reset edit password" (ownership proves identity, so the old password is not
// required). The edit URL/id is unchanged.
func (s *Store) SetEditPassword(site *Site) (string, error) {
	o, err := s.begin()
	if err != nil {
		return "", err
	}
	defer o.done()
	pw := ids.NewEditPassword()
	hash := auth.HashPassword(pw)
	if err := s.Update(site, func(m *Meta) error {
		m.EditPasswordHash = hash
		return nil
	}); err != nil {
		return "", err
	}
	return pw, nil
}

// ByViewID loads a site by its view id (subdomain label / folder name).
func (s *Store) ByViewID(viewID string) (*Site, error) {
	if !ids.ValidID(viewID) {
		return nil, ErrNotFound
	}
	return s.load(filepath.Join(s.sitesDir(), viewID))
}

// ByEditID resolves the edit-index link and loads the site.
func (s *Store) ByEditID(editID string) (*Site, error) {
	if !ids.ValidID(editID) {
		return nil, ErrNotFound
	}
	site, err := s.load(filepath.Join(s.editIndexDir(), editID))
	if err != nil {
		return nil, err
	}
	// The link only finds a candidate; the site's own meta decides. A link
	// whose site names another edit id serves nothing.
	if site.Meta.EditID != editID {
		return nil, ErrNotFound
	}
	return site, nil
}

// ByDomain resolves a custom domain — a host, or a host with a path, exactly
// as attached — and loads the site. A request's path is resolved by
// ResolveAddress, which walks its prefixes. The index link only finds a
// candidate: the address is served only while the site's meta.json lists it
// in CustomDomains (ErrNotFound otherwise, on a follower ErrNotHere). Code
// inside the store that asks "is this address reserved" uses siteAtLink, for
// which a link alone counts.
func (s *Store) ByDomain(domain string) (*Site, error) {
	addr, err := normalizeAddress(domain)
	if err != nil {
		return nil, ErrNotFound
	}
	return s.servedAt(addr)
}

// siteAtLink loads the site the address's index link points at, without
// asking its meta whether it lists the address: a link alone reserves an
// address, so two concurrent attaches cannot both win in the window between
// a link and its meta.
func (s *Store) siteAtLink(addr string) (*Site, error) {
	return s.load(s.addrLink(addr))
}

// servedAt is siteAtLink plus the meta check: the site must list addr. For an
// address the writer has a site for, a follower's is ErrNotHere.
func (s *Store) servedAt(addr string) (*Site, error) {
	site, err := s.siteAtLink(addr)
	if err == nil && !slices.Contains(site.Meta.CustomDomains, addr) {
		err = ErrNotFound
	}
	if err != nil {
		return nil, s.notHere(s.addrLink(addr), err)
	}
	return site, nil
}

// load reads meta.json under dir (following index links) and returns a Site
// handle rooted at the real site directory. While the sites are missing
// (CheckSites) no site is ErrNotFound: that would say it was deleted.
func (s *Store) load(dir string) (*Site, error) {
	meta, err := readMeta(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, s.notFound()
		}
		return nil, err
	}
	if !ids.ValidID(meta.ID) {
		return nil, fmt.Errorf("corrupt meta in %s: bad id", dir)
	}
	return &Site{
		ViewID: meta.ID,
		EditID: meta.EditID,
		Meta:   meta,
		dir:    filepath.Join(s.sitesDir(), meta.ID),
	}, nil
}

// Update atomically mutates a site's metadata: it re-reads the current
// meta.json under the site lock, applies mutate, bumps updated_at, and writes
// it back. site.Meta is refreshed with the result.
func (s *Store) Update(site *Site, mutate func(*Meta) error) error {
	return s.updateUntil(site, mutate, true, time.Time{}, nil)
}

// UpdateObserved is Update for a write that only records what Sitebin
// observed — a domain check's answer, a container's state — and leaves
// updated_at alone. updated_at is the site's last content or settings
// change, the workspace's "Last change": a daily DNS check or a crashed app
// is neither. A write that changes what the site serves (attaching or
// detaching a domain) is a change and goes through Update.
func (s *Store) UpdateObserved(site *Site, mutate func(*Meta) error) error {
	return s.updateUntil(site, mutate, false, time.Time{}, nil)
}

// updateUntil is Update (touch) or UpdateObserved for a caller that would
// rather hear that the site is busy than wait: errLockWait, with nothing read
// or written, when the site lock is not free by deadline. Zero waits as long
// as it takes. move, when set, is UpdateMoving's.
func (s *Store) updateUntil(site *Site, mutate func(*Meta) error, touch bool, deadline time.Time, move func(Meta) error) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	if !l.lockUntil(deadline) {
		return errLockWait
	}
	defer l.Unlock()

	meta, err := readMeta(site.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	if touch {
		if err := site.allows(meta); err != nil {
			return err
		}
	}
	was := meta
	if err := mutate(&meta); err != nil {
		return err
	}
	if touch {
		meta.UpdatedAt = time.Now().UTC()
	}
	write := func() error { return o.change(func() error { return writeMeta(site.dir, meta) }) }
	if move != nil {
		err = s.moving(site.ViewID, was, meta, move, write)
	} else {
		err = write()
	}
	if err != nil {
		return err
	}
	site.Meta = meta
	return nil
}

// Delete removes the site folder and all index links pointing at it. A locked
// site is refused with ErrLocked: the lock is an evidence hold, and this is
// the one operation that cannot be undone, so it is checked here, under the
// site lock, whichever surface asked. Only ForceDelete — the operator's
// explicit takedown — goes past it.
//
// When something in the folder cannot be removed the answer is ErrRemains:
// the site is served to nobody any more and stays known until a later delete
// gets everything (remains.go).
func (s *Store) Delete(site *Site) error { return s.delete(site, false) }

// ForceDelete is Delete for a locked site too. Only the operator's own
// takedowns call it: the instance register's two-step delete and
// `sitebin delete --force`. (The cleanup sweep's retention purge,
// PurgeLocked, deletes a locked site the same way, on its own condition.)
func (s *Store) ForceDelete(site *Site) error { return s.delete(site, true) }

func (s *Store) delete(site *Site, force bool) error {
	return s.deleteChecked(site, func(m *Meta) error {
		// An unreadable meta.json is not a lock: Delete has always removed a
		// site whose meta was damaged, and a lock that cannot be read was
		// never shown anywhere to be relied on.
		if m != nil && m.Held() && !force {
			return ErrLocked
		}
		if m != nil {
			return site.allows(*m)
		}
		return nil
	})
}

// DeleteIfOwner is Delete that first checks, under the site lock, that
// meta.json names owner (never empty) as the site's owner: ErrNotOwner
// otherwise. A site that vanished is ErrNotFound and a meta.json that cannot
// be read is that read error: nothing is deleted on either. A locked site is
// ErrLocked.
func (s *Store) DeleteIfOwner(site *Site, owner string) error {
	return s.deleteChecked(site, func(m *Meta) error {
		if m == nil {
			// The meta could not be read under the lock: say why. A site
			// that vanished is ErrNotFound; any other read error is itself.
			if _, err := readMeta(site.dir); err != nil {
				if os.IsNotExist(err) {
					return ErrNotFound
				}
				return err
			}
			return ErrNotOwner
		}
		if owner == "" || !m.DeletableBy(owner) {
			return ErrNotOwner
		}
		if m.Held() {
			return ErrLocked
		}
		return nil
	})
}

// deleteChecked removes the site once check, handed the meta.json read
// under the site lock (nil when it cannot be read), allows it.
//
// It may run twice (reclaiming), and check with it: the second time it is
// handed the meta.json of the unfinished delete.
func (s *Store) deleteChecked(site *Site, check func(*Meta) error) error {
	var kept *RemainsError
	news := false
	err := s.reclaiming(site, func() error {
		err := s.deleteOnce(site, check)
		if errors.As(err, &kept) {
			news = news || kept.news
		}
		return err
	})
	if err != nil && news {
		kept.log(site)
	}
	return err
}

// deleteOnce is one try of deleteChecked.
func (s *Store) deleteOnce(site *Site, check func(*Meta) error) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()

	meta, err := readMeta(site.dir)
	var m *Meta
	if err == nil {
		m = &meta
	}
	if err := check(m); err != nil {
		return err
	}
	// A push writes into git/ without the site lock: it is cancelled, and
	// its git process waited for, before the folder goes — otherwise git,
	// finishing, recreates sites/<id>/git/objects/xx after the removal. No
	// push may begin until the folder is gone. See gitwrite.go.
	unbar := s.barGitWrites(site.ViewID, ErrNotFound)
	defer unbar()
	s.stopGitWrite(site.ViewID)
	// The stats lock too: a view counted mid-delete would write stats.json
	// into a folder being removed. Taken once the push has ended — a push
	// records its provenance, under this lock, before it ends.
	sl := o.lockStats(site.ViewID)
	sl.Lock()
	defer sl.Unlock()

	if m == nil {
		// What the site was when it was loaded; its addresses may have
		// changed hands since, and are left to the sweep.
		meta = site.Meta
		meta.CustomDomains, meta.Addresses = nil, nil
	}
	var rmErr error
	if err := o.change(func() error {
		rmErr = o.removeSite(site, meta)
		// The repository goes with the folder, and nothing else marks its unit.
		o.mark(SiteGitUnit(site.ViewID), true)
		return nil
	}); err != nil {
		return err
	}
	s.acct.drop(site.ViewID)
	if rmErr != nil {
		return rmErr
	}
	s.mu.Lock()
	delete(s.locks, site.ViewID)
	delete(s.statsLocks, site.ViewID)
	s.mu.Unlock()
	return nil
}

// AllSites iterates every site folder, yielding a Site handle. Used by the
// cleanup worker; tolerates and reports (skips) unreadable entries.
//
// A follower whose copy has no sites/ yet (the applier makes a folder only
// as the parent of an entry) has no sites. Elsewhere, no site is an error
// while the sites are missing (CheckSites), so nothing takes them for deleted.
func (s *Store) AllSites() ([]*Site, error) {
	entries, err := os.ReadDir(s.sitesDir())
	if err != nil {
		if os.IsNotExist(err) && s.Follower() {
			return nil, nil
		}
		return nil, err
	}
	var sites []*Site
	for _, e := range entries {
		if !e.IsDir() || !ids.ValidID(e.Name()) {
			continue
		}
		site, err := s.ByViewID(e.Name())
		if err != nil {
			continue
		}
		sites = append(sites, site)
	}
	if len(sites) == 0 {
		return nil, s.checkSites()
	}
	return sites, nil
}
