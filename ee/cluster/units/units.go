//go:build ee

package units

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Kind is what a unit holds.
type Kind string

const (
	Site            Kind = "site"
	SiteStats       Kind = "site-stats"
	SiteGit         Kind = "site-git"
	Index           Kind = "index"
	Zones           Kind = "zones"
	Reports         Kind = "reports"
	Salts           Kind = "salts"
	Secret          Kind = "secret"
	AbuseRules      Kind = "abuse-rules"
	BackupMark      Kind = "backup-mark"
	ClusterCA       Kind = "cluster-ca"
	ClusterID       Kind = "cluster-id"
	Account         Kind = "account"
	AccountIndex    Kind = "account-index"
	Ownership       Kind = "ownership"
	BillingEvents   Kind = "billing-events"
	License         Kind = "license"
	ContainerLimits Kind = "container-limits"
	CaddyKey        Kind = "caddy"
)

// The names of the units that exist once per cluster.
const (
	NameOwnership       = "ownership"
	NameBillingEvents   = "billing-events"
	NameLicense         = "license"
	NameContainerLimits = "container-limits"
	NameClusterCA       = "cluster-ca"
	NameClusterID       = "cluster-id"
)

// The node-local files of the replication layer, as slash paths below the
// data directory. cluster/node/* is never replicated.
const (
	JournalDir  = "cluster/node/journal"
	StagingDir  = "cluster/node/staging"
	AppliedFile = "cluster/node/applied.json"
	InboxDir    = "cluster/inbox"
)

// ErrBadUnit is Parse's answer to anything that is not a unit name.
var ErrBadUnit = errors.New("units: not a unit name")

// ErrUnclassified is Of's answer to a path no rule names.
var ErrUnclassified = errors.New("units: no rule names this path")

// Unit is a parsed unit name.
type Unit struct {
	Name string
	Kind Kind
	Key  string // view id, index rel, account id, "<kind>/<key>" or a Caddy storage key; empty for the once-per-cluster units
}

// Class says what a path is.
type Class int

const (
	InUnit         Class = iota // below a unit's root, or one
	Structural                  // a folder units sit in
	NodeLocalClass              // never replicated (a const cannot share the name of func NodeLocal)
	Temp                        // a writer's scratch file
)

// Lane is how fast a unit's changes travel.
type Lane int

const (
	LaneFast Lane = iota
	LaneSite
	LaneBulk
)

// keyRe is a clean account id or index key. "." and ".." also match it and
// are refused separately.
var keyRe = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

func validKey(s string) bool { return keyRe.MatchString(s) && s != "." && s != ".." }

var accountIndexKinds = []string{"email", "oauth", "billing", "token"}

var fixedNames = map[string]Kind{
	store.UnitZones:      Zones,
	store.UnitReports:    Reports,
	store.UnitSalts:      Salts,
	store.UnitSecret:     Secret,
	store.UnitAbuseRules: AbuseRules,
	store.UnitBackupMark: BackupMark,
	NameClusterCA:        ClusterCA,
	NameClusterID:        ClusterID,
	NameOwnership:        Ownership,
	NameBillingEvents:    BillingEvents,
	NameLicense:          License,
	NameContainerLimits:  ContainerLimits,
}

// AccountName is the unit of one account's folder.
func AccountName(id string) string { return "account/" + id }

// AccountIndexName is the unit of one account index entry.
func AccountIndexName(kind, key string) string { return "account-index/" + kind + "/" + key }

// Caddy's storage: Caddy keeps its certificates,
// keys, ACME accounts and OCSP staples below <data>/caddy, one file per
// storage key, and every key is a unit of its own, caddy/<key>, so a
// follower's Caddy serves the writer's certificates from its own copy. The
// Caddyfile Sitebin writes there and Caddy's locks/ are the node's own.
const (
	caddyDir   = "caddy"
	caddyFile  = "Caddyfile" // the node's generated config, below caddyDir
	caddyLocks = "locks"     // Caddy's file locks, below caddyDir
)

// The bounds of a Caddy storage key, in bytes.
const (
	caddyKeyMax = 1024 // the whole key
	caddySegMax = 255  // one of its segments (a file name)
)

// CaddyTempPrefix starts the writer's certstore's temp name for a key: a
// sibling in the key's folder, <key's folder>/.sitebin-tmp-<16 lowercase
// hex>, a whole segment renamed onto the key. Its length is
// fixed (29 bytes), so a valid key's 255-byte last segment never makes a temp
// name the file system refuses.
const CaddyTempPrefix = ".sitebin-tmp-"

// caddyTmpRe is the certstore's temp, a whole segment.
var caddyTmpRe = regexp.MustCompile(`^` + regexp.QuoteMeta(CaddyTempPrefix) + `[0-9a-f]{16}$`)

// CaddyName is the unit of one Caddy storage key.
func CaddyName(key string) string { return caddyDir + "/" + key }

// ValidCaddyKey reports whether key can be a Caddy storage key that
// replicates: 1 to 1024 bytes of "/"-separated segments, each 1 to 255
// bytes, neither "." nor ".." nor the certstore's temp segment, every byte
// printable ASCII other than "\" and the space; and neither the Caddyfile
// nor locks/ (nor anything below either: both are node-local). A key that
// only ends in ".sitebin-tmp-<hex>" is a key. Caddy's own keys never hold
// the bytes a Windows file name refuses, so the rule does not refuse them
// either.
func ValidCaddyKey(key string) bool {
	if len(key) < 1 || len(key) > caddyKeyMax {
		return false
	}
	for i := 0; i < len(key); i++ {
		if c := key[i]; c <= ' ' || c > '~' || c == '\\' {
			return false
		}
	}
	for _, s := range strings.Split(key, "/") {
		if len(s) < 1 || len(s) > caddySegMax || s == "." || s == ".." || caddyTmpRe.MatchString(s) {
			return false
		}
	}
	return !under(key, caddyFile) && !under(key, caddyLocks)
}

// Parse reads a unit name. Anything that is not exactly one is ErrBadUnit.
func Parse(name string) (Unit, error) {
	bad := fmt.Errorf("%w: %q", ErrBadUnit, name)
	if k, ok := fixedNames[name]; ok {
		return Unit{Name: name, Kind: k}, nil
	}
	if rest, ok := strings.CutPrefix(name, "site/"); ok {
		if _, ok := store.CoreUnitRoots(name); !ok {
			return Unit{}, bad
		}
		id, sub, _ := strings.Cut(rest, "/")
		switch sub {
		case "":
			return Unit{Name: name, Kind: Site, Key: id}, nil
		case "stats":
			return Unit{Name: name, Kind: SiteStats, Key: id}, nil
		default:
			return Unit{Name: name, Kind: SiteGit, Key: id}, nil
		}
	}
	if rel, ok := strings.CutPrefix(name, "index/"); ok {
		if _, ok := store.CoreUnitRoots(name); !ok {
			return Unit{}, bad
		}
		return Unit{Name: name, Kind: Index, Key: rel}, nil
	}
	if id, ok := strings.CutPrefix(name, "account/"); ok {
		if !validKey(id) {
			return Unit{}, bad
		}
		return Unit{Name: name, Kind: Account, Key: id}, nil
	}
	if rest, ok := strings.CutPrefix(name, "account-index/"); ok {
		kind, key, found := strings.Cut(rest, "/")
		if !found || !slices.Contains(accountIndexKinds, kind) || !validKey(key) {
			return Unit{}, bad
		}
		return Unit{Name: name, Kind: AccountIndex, Key: kind + "/" + key}, nil
	}
	if key, ok := strings.CutPrefix(name, caddyDir+"/"); ok {
		if !ValidCaddyKey(key) {
			return Unit{}, bad
		}
		return Unit{Name: name, Kind: CaddyKey, Key: key}, nil
	}
	return Unit{}, bad
}

// Roots are the paths (slash, below the data dir) the unit holds.
func (u Unit) Roots() []string {
	switch u.Kind {
	case Account:
		return []string{"accounts/" + u.Key}
	case AccountIndex:
		return []string{"account-index/" + u.Key}
	case Ownership:
		return []string{"ownership"}
	case BillingEvents:
		return []string{"billing-events"}
	case License:
		return []string{"license"}
	case ContainerLimits:
		return []string{"containers/limits.json"}
	case ClusterCA:
		return []string{"cluster/ca"}
	case ClusterID:
		return []string{"cluster/id"}
	case CaddyKey:
		return []string{CaddyName(u.Key)}
	}
	roots, _ := store.CoreUnitRoots(u.Name)
	return roots
}

func under(p, base string) bool { return p == base || strings.HasPrefix(p, base+"/") }

// Contains reports whether rel is a root of the unit or below one.
func (u Unit) Contains(rel string) bool {
	return slices.ContainsFunc(u.Roots(), func(r string) bool { return under(rel, r) })
}

// Serving reports whether the unit changes what a visitor is served: a stale
// copy of it is a stale site. A Caddy key is: a follower without the
// writer's certificate cannot answer TLS for the name.
func (u Unit) Serving() bool {
	switch u.Kind {
	case Site, Index, Zones, Salts, Secret, CaddyKey:
		return true
	}
	return false
}

// Lane is the lane the unit's changes travel in.
func (u Unit) Lane() Lane {
	switch u.Kind {
	case Site:
		return LaneSite
	case Index, Zones, Salts, Secret, ClusterCA, ClusterID, CaddyKey:
		return LaneFast
	}
	return LaneBulk
}

// nodeLocal are the entries never replicated.
var nodeLocal = []string{
	"cluster/cluster.json", "cluster/node", "cluster/lock", "cluster/left", "cluster/inbox",
	"cluster/diverged", "cluster/restored",
	caddyDir + "/" + caddyFile, caddyDir + "/" + caddyLocks, "caddy-home", "gitstate", "tmp",
}

// NodeLocal lists the node-local entries: a path equal to one or below it is
// node-local. The applier's Deny list.
func NodeLocal() []string { return slices.Clone(nodeLocal) }

func isNodeLocal(rel string) bool {
	return slices.ContainsFunc(nodeLocal, func(n string) bool { return under(rel, n) })
}

// Temporary names: a temp rule applies only at the
// exact place where Sitebin's own writer (or git) puts that temp file, in the
// shape the writer gives it, and never to a name a user can choose. A rule
// that matched a user's name would make that path silently never replicate,
// and it would not even reach Unclassified.
//
// The places where users choose names have NO temp rule beyond the writer's
// exact shape: the four index folders (their writer is a bare symlink), the
// zone files, the refs and paths of a Git repository, and a site's files/.
// The one name left that a user could choose is files/<name>.sbtmp-<8 hex>:
// up to 1.2.1 WebDAV and FTP's staged write had its temp file there (it is in
// tmp/ now), and a node of a cluster may still run that. The other
// writer, files.go's "<name>.sbtmp", runs under the site lock, which a
// manifest also takes, so a manifest never sees one in flight, and a crash
// leftover is an ordinary file. Below caddy/, only the certstore's own temp
// counts: a whole segment CaddyTempPrefix + 16 lowercase hex,
// which ValidCaddyKey refuses in any key, so no key is ever hidden by it.
var (
	sbtmpRe     = regexp.MustCompile(`\.sbtmp-[0-9a-f]{8}$`)                                // up to 1.2.1: rel + ".sbtmp-" + 8 hex
	importedTmp = regexp.MustCompile(`^imported\.json\.tmp\d*$`)                            // os.CreateTemp(dir, "imported.json.tmp*")
	eventTmp    = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}\.(jsonl|sum\.json|over)\.tmp\d*$`) // analytics' day files
	saltTmp     = regexp.MustCompile(`^\.tmp-\d*$`)                                         // os.CreateTemp(dir, ".tmp-")
	dotTmpRe    = regexp.MustCompile(`\.tmp(-\d+)?$`)                                       // "<name>.tmp" and WriteFileAtomic's "<name>.tmp-<digits>"
	clusterTmp  = regexp.MustCompile(`\.tmp-\d+$|^id-\d+\.tmp$`)                            // writeDurable, LoadOrCreateID
	backupTmp   = regexp.MustCompile(`^\.backup-last-\d+\.tmp$`)                            // WriteBackupMark
	limitsTmp   = regexp.MustCompile(`^\.limits-\d+$`)                                      // containers' writeFileAtomic
)

// siteTempNames are the temp files of a site folder's own writers.
var siteTempNames = []string{"meta.json.tmp", "stats.json.tmp", "provenance.jsonl.tmp"}

// IsTemp reports whether rel is, or lies below, a temporary file or folder
// one of Sitebin's own writers makes, at the place and in the shape that
// writer gives it. A user's notes.tmp, foo.sbtmp, domain or branch is content.
func IsTemp(rel string) bool {
	segs := strings.Split(rel, "/")
	for i := range segs {
		if tempAt(segs, i) {
			return true
		}
	}
	return false
}

// tempAt reports whether the component segs[i] is a temporary name.
func tempAt(segs []string, i int) bool {
	base := segs[i]
	n := len(segs)
	switch segs[0] {
	case sitesDir:
		if n < 3 {
			return false
		}
		switch segs[2] {
		case "files":
			return i >= 3 && sbtmpRe.MatchString(base)
		case "git":
			return i >= 3 && gitTemp(segs, i)
		case "analytics":
			return (i == 3 && importedTmp.MatchString(base)) || (i == 4 && segs[3] == "events" && eventTmp.MatchString(base))
		}
		return i == 2 && (strings.HasPrefix(base, ".replace-") || slices.Contains(siteTempNames, base))
	case "zones": // writeZone: "<zone>.json.tmp", in zones/ and zones/pending/
		return (i == 1 || (i == 2 && segs[1] == "pending")) && strings.HasSuffix(base, ".json.tmp")
	case "analytics": // the salts: ".tmp-<digits>"
		return i == 2 && segs[1] == "salts" && saltTmp.MatchString(base)
	case "accounts", "ownership":
		return i >= 2 && dotTmpRe.MatchString(base)
	case "license":
		return i == 1 && dotTmpRe.MatchString(base)
	case "containers":
		return i == 1 && limitsTmp.MatchString(base)
	case "cluster":
		return i >= 1 && clusterTmp.MatchString(base)
	case caddyDir: // the certstore's ".sitebin-tmp-<16 hex>", a whole segment no key may hold
		return i >= 1 && caddyTmpRe.MatchString(base)
	}
	// the data folder itself: the backup note's temp
	return i == 0 && n == 1 && backupTmp.MatchString(base)
}

// gitTemp: git's own scratch files. Git forbids a ref name ending in ".lock",
// so a "*.lock" anywhere below git/ is git's lock and no user's ref; the
// "tmp_*" and ".tmp-*" names are git's only below objects/ (refs/heads/tmp_fix
// is a branch); "incoming-*" and "tmp_objdir-*" are objects/'s quarantine
// folders.
func gitTemp(segs []string, i int) bool {
	base := segs[i]
	if strings.HasSuffix(base, ".lock") {
		return true
	}
	if len(segs) < 5 || segs[3] != "objects" || i < 4 {
		return false
	}
	if strings.HasPrefix(base, "tmp_") || strings.HasPrefix(base, ".tmp-") {
		return true
	}
	return i == 4 && (strings.HasPrefix(base, "incoming-") || strings.HasPrefix(base, "tmp_objdir-"))
}

// Skip reports what a snapshot leaves out: node-local and temporary paths.
// A folder below caddy/ is structural whatever its name (the certstore's
// temp is a file), as Of says.
func Skip(rel string, isDir bool) bool {
	if isNodeLocal(rel) {
		return true
	}
	return !(isDir && caddyFolder(rel)) && IsTemp(rel)
}

// caddyFolder reports whether rel, a folder, lies below caddy/.
func caddyFolder(rel string) bool { return strings.HasPrefix(rel, caddyDir+"/") }

// SkipAt is a manifest's skip at now: temporary files, and a salt past its
// life, so a follower that pruned it and a writer
// that has not yet agree on the unit's digest.
func SkipAt(now time.Time) func(rel string) bool {
	return func(rel string) bool { return IsTemp(rel) || analytics.SaltPathExpired(rel, now) }
}

const sitesDir = "sites"

// Of classifies rel, a clean slash path below the data directory. The unit is
// set for InUnit only. A path no rule names is ErrUnclassified, and the error
// names it.
func Of(rel string, isDir bool) (Unit, Class, error) {
	unclassified := func() (Unit, Class, error) {
		return Unit{}, 0, fmt.Errorf("%w: %s", ErrUnclassified, rel)
	}
	in := func(name string) (Unit, Class, error) {
		u, err := Parse(name)
		if err != nil {
			return unclassified()
		}
		return u, InUnit, nil
	}
	if rel == "" || rel == "." {
		return Unit{}, Structural, nil
	}
	// A backslash is a name byte on unix and a separator on Windows.
	if strings.HasPrefix(rel, "/") || strings.HasSuffix(rel, "/") || strings.Contains(rel, "//") || !fsx.NameBytesOK(rel) {
		return unclassified()
	}
	if isNodeLocal(rel) {
		return Unit{}, NodeLocalClass, nil
	}
	// caddy/ and every folder below it hold Caddy's keys; the certstore's
	// temp is a file, so a folder is never one, whatever its name.
	if rel == caddyDir || (isDir && caddyFolder(rel)) {
		return Unit{}, Structural, nil
	}
	if IsTemp(rel) {
		return Unit{}, Temp, nil
	}
	segs := strings.Split(rel, "/")
	n := len(segs)
	switch segs[0] {
	case sitesDir:
		if n == 1 {
			return Unit{}, Structural, nil
		}
		id := segs[1]
		if !ids.ValidID(id) {
			return unclassified()
		}
		if n == 2 {
			return Unit{}, Structural, nil
		}
		switch segs[2] {
		case "meta.json":
			if n == 3 {
				return in("site/" + id)
			}
		case "files":
			return in("site/" + id)
		case "stats.json", "provenance.jsonl":
			if n == 3 {
				return in("site/" + id + "/stats")
			}
		case "analytics":
			return in("site/" + id + "/stats")
		case "git":
			return in("site/" + id + "/git")
		}
	case "edit-index", "domain-index", "address-index":
		switch n {
		case 1:
			return Unit{}, Structural, nil
		case 2:
			return in("index/" + rel)
		}
	case "path-index":
		switch n {
		case 1, 2:
			return Unit{}, Structural, nil
		case 3:
			return in("index/" + rel)
		}
	case "zones":
		return in(store.UnitZones)
	case "reports":
		return in(store.UnitReports)
	case ".secret":
		if n == 1 {
			return in(store.UnitSecret)
		}
	case store.AbuseRulesFile:
		if n == 1 {
			return in(store.UnitAbuseRules)
		}
	case store.BackupMarkFile:
		if n == 1 {
			return in(store.UnitBackupMark)
		}
	case "analytics":
		switch {
		case n == 1:
			return Unit{}, Structural, nil
		case segs[1] == "salts":
			return in(store.UnitSalts)
		}
	case "accounts":
		if n == 1 {
			return Unit{}, Structural, nil
		}
		return in(AccountName(segs[1]))
	case "account-index":
		switch n {
		case 1:
			return Unit{}, Structural, nil
		case 2:
			if slices.Contains(accountIndexKinds, segs[1]) {
				return Unit{}, Structural, nil
			}
		case 3:
			return in(AccountIndexName(segs[1], segs[2]))
		}
	case "ownership":
		return in(NameOwnership)
	case "billing-events":
		return in(NameBillingEvents)
	case "license":
		return in(NameLicense)
	case "containers":
		switch {
		case n == 1:
			return Unit{}, Structural, nil
		case rel == "containers/limits.json":
			return in(NameContainerLimits)
		}
	case "cluster":
		switch {
		case n == 1:
			return Unit{}, Structural, nil
		case segs[1] == "ca":
			return in(NameClusterCA)
		case rel == "cluster/id":
			return in(NameClusterID)
		}
	case caddyDir:
		// a file below caddy/: its key's unit, when it is a valid key
		return in(rel)
	}
	return unclassified()
}

// WalkResult is what Walk found.
type WalkResult struct {
	Units        map[string]Listed // every unit present, by name
	Unclassified []string          // paths no rule names: left out, never deleted
	// Failed names the units whose listing failed (an unreadable folder in
	// them). Such a unit is UNKNOWN to every consumer: not absent, never
	// deleted, and it has no manifest and no digest here. Names only: the error text is logged.
	Failed []string
}

// Listed is a unit Walk listed. It holds the digest and not the manifest: the
// manifests of all units together have no bound.
type Listed struct{ digest string }

// Digest is the digest of the unit's manifest.
func (l Listed) Digest() string { return l.digest }

// loggedOnce remembers the unclassified paths already logged, per data
// folder, so a poll that walks every few seconds says it once. It is bounded:
// past loggedMax entries it starts over (a path is then logged once more).
var (
	loggedMu   sync.Mutex
	loggedOnce = map[string]bool{}
)

const loggedMax = 1000

// firstTime reports whether key was not logged yet, and remembers it.
func firstTime(key string) bool {
	loggedMu.Lock()
	defer loggedMu.Unlock()
	if loggedOnce[key] {
		return false
	}
	if len(loggedOnce) >= loggedMax {
		clear(loggedOnce)
	}
	loggedOnce[key] = true
	return true
}

// Walk lists every unit present below root. It classifies with Of while it
// walks once, never descends into a unit (store.WalkUnit does, with SkipAt)
// and leaves a path no rule names out, logging each once per process.
//
// It fails only when the data folder or a structural folder (sites/,
// accounts/, an index folder, ...) cannot be listed. A unit that cannot be
// listed is recorded in Failed and the walk goes on.
func Walk(root *os.Root, now time.Time, log *slog.Logger) (WalkResult, error) {
	if log == nil {
		log = slog.Default()
	}
	res := WalkResult{Units: map[string]Listed{}}
	found := map[string]bool{}
	failed := map[string]bool{}
	var visit func(dir string) error
	visit = func(dir string) error {
		entries, err := fs.ReadDir(root.FS(), dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil // vanished
		}
		if err != nil {
			// A site's own folder is no structural folder of the cluster: its
			// three units are unknown, the others go on.
			if segs := strings.Split(dir, "/"); len(segs) == 2 && segs[0] == sitesDir && ids.ValidID(segs[1]) {
				log.Warn("units: a site folder cannot be listed; its units are left unknown", "site", segs[1], "err", err)
				for _, n := range []string{store.SiteUnit(segs[1]), store.SiteStatsUnit(segs[1]), store.SiteGitUnit(segs[1])} {
					failed[n] = true
				}
				return nil
			}
			return fmt.Errorf("units: list %s: %w", dir, err)
		}
		for _, e := range entries {
			rel := e.Name()
			if dir != "." {
				rel = dir + "/" + rel
			}
			u, class, err := Of(rel, e.IsDir())
			switch {
			case err == nil && class == InUnit:
				found[u.Name] = true
			case err == nil && class == Structural && e.IsDir():
				if err := visit(rel); err != nil {
					return err
				}
			case err == nil && class != Structural:
				// node-local or temporary: not ours to list
			default: // unclassified, or a folder name that is not a real folder
				res.Unclassified = append(res.Unclassified, rel)
				if firstTime(root.Name() + "\x00" + rel) {
					log.Warn("units: a path in the data folder belongs to no unit; it is left out of replication and never deleted", "path", rel)
				}
			}
		}
		return nil
	}
	if err := visit("."); err != nil {
		return WalkResult{}, err
	}
	names := make([]string, 0, len(found))
	for n := range found {
		names = append(names, n)
	}
	sort.Strings(names)
	skip := SkipAt(now)
	for _, name := range names {
		u, err := Parse(name)
		if err != nil {
			return WalkResult{}, err
		}
		m, err := store.WalkUnit(root, name, u.Roots(), skip)
		if err != nil {
			log.Warn("units: a unit cannot be listed; it is left unknown", "unit", name, "err", err)
			failed[name] = true
			continue
		}
		res.Units[name] = Listed{digest: m.Digest()}
	}
	for n := range failed {
		delete(res.Units, n)
		res.Failed = append(res.Failed, n)
	}
	sort.Strings(res.Failed)
	sort.Strings(res.Unclassified)
	return res, nil
}
