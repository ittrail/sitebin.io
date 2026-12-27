package store

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// The apply funnel: the one place a cluster follower writes replicated data
// into its data root. The store refuses every write on a
// follower (ErrFollower); the applier is how the writer's units land.
//
// It is not a user write: the writer already scanned these bytes and checked
// their quotas, so the applier neither scans nor counts. What it keeps is
// confinement and order:
//
//   - Every operation goes through an os.Root of the data dir, and every
//     parent of a path is Lstat-ed and must be a real directory, so nothing is
//     ever written, moved or removed through a link — not out of the data
//     root, and not into another site inside it.
//   - Nothing is written outside the unit's roots, into a node-local path
//     (Deny) or into staging.
//   - A unit commits in a fixed order that never leaves the follower looser
//     than the writer: the strictest
//     meta and the trust marker's removal first (each attempted whatever
//     came of the other), then the files, then the deletions,
//     and only then the final meta and the trust marker. A site's meta.json
//     and trust marker move only by those steps, never in a plain list.
//   - A follower runs as an ordinary user, so a folder the writer keeps
//     read-only is made writable for its owner for each change in it, and
//     ends with its planned mode.
//   - A commit is all-or-nothing and survives a crash: the plan is validated
//     whole before anything is written, then written durably to the unit's
//     staging folder (the commit point). Every step after it is idempotent,
//     and Resume runs an interrupted plan again from the start. A step that
//     fails keeps the plan; nothing is ever deleted because of an error.

// ErrApplyRefused is a plan, or a path, the applier will not take: not clean,
// outside the unit, node-local or in staging, a link or index entry where
// none may be, an index unit holding anything but its link, a site's meta or
// trust marker in a plain list, a meta that does not parse, a parent that is
// no real directory, or a file with no staged copy that differs from the
// local one; or a unit whose root holds a node-local path or the staging, or
// a cluster unit's root in the core's areas. A refused commit wrote nothing.
var ErrApplyRefused = errors.New("store: replication plan refused")

// applyRename is every rename the applier makes, swappable so a test can fail
// one (a disk that fills in the middle of a commit). TestWritePathCensus
// counts its call sites like any other write.
var applyRename = func(r *os.Root, from, to string) error {
	return fsx.Into(r, from, r, to, func() error { return r.Rename(from, to) })
}

// ApplierOptions configure an Applier.
type ApplierOptions struct {
	// StagingRel is the staging folder, a slash path below the data dir (the
	// follower's units.StagingDir). Nothing below it is ever a unit's entry.
	StagingRel string
	// Deny are slash paths never written: a path equal to one or below it
	// (the node-local entries, units.NodeLocal()).
	Deny []string
	// Expired names entries that are never written
	// (analytics.SaltPathExpired at the local clock). Commit drops them from
	// a plan's entries and deletes a local copy instead; nil drops nothing.
	Expired func(rel string) bool
}

// Applier commits staged units into one data dir. It is safe for concurrent
// use on different units; one unit is staged and committed by one caller at
// a time.
type Applier struct {
	dir  string // the data dir, absolute: makeLink and the junction fallback need it
	root *os.Root
	o    ApplierOptions
	// treeMu orders creating a parent folder, together with the entry put in
	// it, against removing an empty site or path-index host folder, which the
	// units of one site or host share.
	treeMu sync.Mutex
}

// Staged is one unit's staging: the copies of the files that differ, and,
// once committed, the plan.
type Staged struct {
	a     *Applier
	unit  string
	roots []string
	site  string // the view id of a site/<id> unit, else ""
	dir   string // the staging folder, slash path below the data dir
	done  bool   // committed or discarded
}

// MetaWrite is one write of a site's meta.json: the bytes with their time and
// mode, or its removal.
type MetaWrite struct {
	Absent bool   `json:"absent,omitempty"` // remove meta.json
	Bytes  []byte `json:"bytes,omitempty"`
	Mtime  int64  `json:"mtime"`
	Mode   uint32 `json:"mode"`
}

// Plan is what one commit does to a unit, in this order.
type Plan struct {
	Unit string `json:"unit"`
	// Site is set for a site/<id> unit, always, to its view id: its
	// meta.json and files/.sitebin-trusted move only by the four fields
	// below. On any other unit those four are empty.
	Site    string     `json:"site,omitempty"`
	Strict  *MetaWrite `json:"strict,omitempty"`  // step 1
	Untrust bool       `json:"untrust,omitempty"` // step 1: remove files/.sitebin-trusted
	Entries []Entry    `json:"entries"`           // step 2a: the unit's entries as they must be
	Delete  []string   `json:"delete"`            // step 2b
	Final   *MetaWrite `json:"final,omitempty"`   // step 3
	Trust   *Entry     `json:"trust,omitempty"`   // step 3: create the trust marker as this entry
}

// The steps a commit passes; between(step) runs after each.
const (
	stepPlan      = "plan"
	stepStrict    = "strict"
	stepFiles     = "files"
	stepDeletions = "deletions"
	stepFinal     = "final"
)

// The names inside a unit's staging folder.
const (
	planFile = "plan.json"
	planTemp = "plan.json.tmp"
	metaTemp = "meta.tmp"
)

// stagedPlan is plan.json: the plan, and the roots it was validated against
// (a cluster unit's roots are not the core's to know).
type stagedPlan struct {
	Roots []string `json:"roots"`
	Plan  Plan     `json:"plan"`
}

func refusef(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrApplyRefused}, args...)...)
}

// cleanRel reports whether p is a clean, local slash path: relative, no ".."
// element, bytes that name a path here exactly (fsx.NameBytesOK: no NUL; on
// Windows no backslash and valid UTF-8), nothing path.Clean
// would change.
func cleanRel(p string) bool {
	if p == "" || p == "." || path.Clean(p) != p || path.IsAbs(p) || !fsx.NameBytesOK(p) {
		return false
	}
	for _, s := range strings.Split(p, "/") {
		if s == ".." {
			return false
		}
	}
	return filepath.IsLocal(filepath.FromSlash(p))
}

// under reports whether p is base or below it.
func under(p, base string) bool { return p == base || strings.HasPrefix(p, base+"/") }

// realDir is a directory that is no link (nor a Windows junction).
func realDir(fi fs.FileInfo) bool { return fi.IsDir() && !linkLike(fi.Mode()) }

// unitKey names a unit's staging folders: unit names hold slashes, and a
// folder name must stay short.
func unitKey(unit string) string {
	sum := sha256.Sum256([]byte(unit))
	return hex.EncodeToString(sum[:16])
}

// stagedName is the name of a path's staged copy, flat in the staging folder.
func stagedName(rel string) string {
	sum := sha256.Sum256([]byte(rel))
	return "f-" + hex.EncodeToString(sum[:])
}

// OpenApplier opens the applier over dataDir. It writes nothing until a
// unit is staged.
func OpenApplier(dataDir string, o ApplierOptions) (*Applier, error) {
	if !cleanRel(o.StagingRel) {
		return nil, fmt.Errorf("store: applier staging %q is not a clean relative path", o.StagingRel)
	}
	for _, d := range o.Deny {
		if !cleanRel(d) {
			return nil, fmt.Errorf("store: applier deny entry %q is not a clean relative path", d)
		}
	}
	dir, err := filepath.Abs(dataDir)
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	o.Deny = slices.Clone(o.Deny)
	return &Applier{dir: dir, root: root, o: o}, nil
}

// Close releases the data dir.
func (a *Applier) Close() error { return a.root.Close() }

// denied reports whether rel is node-local or in staging.
func (a *Applier) denied(rel string) bool {
	return slices.ContainsFunc(a.barred(), func(d string) bool { return under(rel, d) })
}

// holdsDenied reports whether a node-local path or the staging lies below
// rel.
func (a *Applier) holdsDenied(rel string) bool {
	return slices.ContainsFunc(a.barred(), func(d string) bool { return under(d, rel) })
}

func (a *Applier) barred() []string { return append(slices.Clone(a.o.Deny), a.o.StagingRel) }

// coreAreas are the folders and files only core units hold: a cluster unit's
// root may neither lie in one nor hold one.
var coreAreas = func() []string {
	areas := append([]string{sitesDirName}, indexDirs...)
	for _, u := range []string{UnitZones, UnitReports, UnitSalts, UnitSecret, UnitAbuseRules, UnitBackupMark} {
		r, _ := CoreUnitRoots(u)
		areas = append(areas, r...)
	}
	return areas
}()

// handle checks a unit and its roots and returns its Staged, without a
// staging folder yet. A root is clean, and neither lies in nor holds a
// node-local path or the staging. A core unit's roots must be the core's
// (CoreUnitRoots); a site or index name the core does not know is refused,
// and any other unit's roots stay out of the core's areas.
func (a *Applier) handle(unit string, roots []string) (*Staged, error) {
	if unit == "" || strings.ContainsRune(unit, 0) || len(roots) == 0 {
		return nil, refusef("unit %q with roots %q", unit, roots)
	}
	core, isCore := CoreUnitRoots(unit)
	for _, r := range roots {
		if !cleanRel(r) || a.denied(r) || a.holdsDenied(r) {
			return nil, refusef("unit %q: root %q", unit, r)
		}
		if !isCore && slices.ContainsFunc(coreAreas, func(c string) bool { return under(r, c) || under(c, r) }) {
			return nil, refusef("unit %q: root %q is the core's", unit, r)
		}
	}
	switch {
	case isCore && !slices.Equal(core, roots):
		return nil, refusef("unit %q: roots %q are not its own", unit, roots)
	case !isCore && (strings.HasPrefix(unit, "site/") || strings.HasPrefix(unit, "index/")):
		return nil, refusef("unit %q is malformed", unit)
	}
	st := &Staged{a: a, unit: unit, roots: slices.Clone(roots)}
	if id, ok := strings.CutPrefix(unit, "site/"); ok && !strings.Contains(id, "/") {
		st.site = id
	}
	return st, nil
}

// stagingDirs lists the staging folder (nil when there is none).
func (a *Applier) stagingDirs() ([]string, error) {
	f, err := a.root.Open(a.o.StagingRel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	names, err := f.Readdirnames(-1)
	sort.Strings(names)
	return names, err
}

// Stage opens a fresh staging folder for unit, whose entries live below
// roots, and discards every earlier staging of the unit, including a plan
// that never finished: the tree it left is as strict as its step 1 made it,
// and the new plan starts from that tree.
func (a *Applier) Stage(unit string, roots []string) (*Staged, error) {
	st, err := a.handle(unit, roots)
	if err != nil {
		return nil, err
	}
	if err := a.root.MkdirAll(a.o.StagingRel, 0o700); err != nil {
		return nil, err
	}
	names, err := a.stagingDirs()
	if err != nil {
		return nil, err
	}
	key := unitKey(unit)
	for _, n := range names {
		if strings.HasPrefix(n, key+"-") {
			if err := a.root.RemoveAll(a.o.StagingRel + "/" + n); err != nil {
				return nil, err
			}
		}
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	st.dir = a.o.StagingRel + "/" + key + "-" + hex.EncodeToString(rnd[:])
	if err := a.root.Mkdir(st.dir, 0o700); err != nil {
		return nil, err
	}
	return st, nil
}

func (st *Staged) metaRel() string  { return sitesDirName + "/" + st.site + "/meta.json" }
func (st *Staged) trustRel() string { return sitesDirName + "/" + st.site + "/files/" + TrustedMarker }
func (st *Staged) stagedRel(rel string) string {
	return st.dir + "/" + stagedName(rel)
}

// usable refuses a staging that was committed, discarded, or replaced by a
// later Stage of its unit.
func (st *Staged) usable() error {
	if st.done {
		return errors.New("store: this staging was committed or discarded")
	}
	fi, err := st.a.root.Lstat(st.dir)
	if err != nil || !realDir(fi) {
		return errors.New("store: this staging was discarded by a later one")
	}
	return nil
}

// inRoots reports whether rel is one of the unit's roots or below one.
func (st *Staged) inRoots(rel string) bool {
	return slices.ContainsFunc(st.roots, func(r string) bool { return under(rel, r) })
}

// siteControl reports whether rel is a site's meta.json or its trust marker,
// or below one. They move only by a site plan's meta and trust steps,
// whatever unit a plan is for.
func siteControl(rel string) bool {
	s := strings.Split(rel, "/")
	if len(s) < 3 || s[0] != sitesDirName {
		return false
	}
	site := s[0] + "/" + s[1]
	return under(rel, site+"/meta.json") || under(rel, site+"/files/"+TrustedMarker)
}

// pathOK refuses rel unless the unit may hold it.
func (st *Staged) pathOK(rel string) error {
	switch {
	case !cleanRel(rel):
		return refusef("%q is not a clean relative path", rel)
	case !st.inRoots(rel):
		return refusef("%q is outside unit %q", rel, st.unit)
	case st.a.denied(rel):
		return refusef("%q is node-local", rel)
	case siteControl(rel):
		return refusef("%q moves only by a plan's meta and trust steps", rel)
	}
	return nil
}

// File creates the staged copy for the entry at rel; the caller writes it
// and closes it. A second call for rel starts it again.
func (st *Staged) File(rel string) (*os.File, error) {
	if err := st.usable(); err != nil {
		return nil, err
	}
	if err := st.pathOK(rel); err != nil {
		return nil, err
	}
	return st.a.root.OpenFile(st.stagedRel(rel), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
}

// Basis opens the local regular file at rel read-only, as the basis of a
// delta; nil, nil when there is none (missing, not a regular file, or below
// a parent that is no real directory).
func (st *Staged) Basis(rel string) (*os.File, error) {
	if err := st.pathOK(rel); err != nil {
		return nil, err
	}
	in, err := st.a.parentsReal(rel, nil)
	if err != nil || !in {
		return nil, err
	}
	fi, err := st.a.root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() {
		return nil, nil
	}
	return st.a.root.Open(rel)
}

// isUnitStaging reports whether name is a unit's staging folder, as Stage
// names it: unitKey, "-", 16 hex digits.
func isUnitStaging(name string) bool {
	key, rnd, ok := strings.Cut(name, "-")
	return ok && len(key) == 32 && len(rnd) == 16 && isHex(key) && isHex(rnd)
}

func isHex(s string) bool {
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Adopt makes the regular file at src the staged copy of the entry at rel,
// as if it had been written through File: a caller that fetched it before
// it staged the unit (into a scratch folder of its own below the staging,
// outside every unit's staging) moves it in instead of copying it. src is
// moved: renamed through the data root, or copied and removed when the
// rename fails. Nothing is followed through a link: every parent of src must
// be a real directory and src a regular file. The plan's validations still
// apply at Commit (the copy's size must be its entry's).
func (st *Staged) Adopt(rel, src string) error {
	a := st.a
	if err := st.usable(); err != nil {
		return err
	}
	if err := st.pathOK(rel); err != nil {
		return err
	}
	scratch, ok := strings.CutPrefix(src, a.o.StagingRel+"/")
	if !cleanRel(src) || !ok {
		return refusef("%q is not below the staging", src)
	}
	if first, _, _ := strings.Cut(scratch, "/"); isUnitStaging(first) {
		return refusef("%q is inside a unit's staging", src)
	}
	in, err := a.parentsReal(src, nil)
	if err != nil {
		return err
	}
	if !in {
		return refusef("%q is below something that is no real directory", src)
	}
	fi, err := a.root.Lstat(src)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() {
		return refusef("%q is no regular file", src)
	}
	dst := st.stagedRel(rel)
	if applyRename(a.root, src, dst) == nil {
		return nil
	}
	in2, err := a.root.Open(src)
	if err != nil {
		return err
	}
	defer in2.Close()
	out, err := a.root.OpenFile(dst, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in2)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	in2.Close()
	return a.root.Remove(src)
}

// Discard removes the staging.
func (st *Staged) Discard() error {
	st.done = true
	return st.a.root.RemoveAll(st.dir)
}

// Commit applies p in its fixed order (see the comment at the top of this
// file). A plan that does not validate is ErrApplyRefused: the staging is
// discarded and the tree is unchanged. Once plan.json is written, an error
// leaves it for Resume (or a later Stage of the unit) and the tree at least
// as strict as step 1 made it. between, nil in production, runs after each
// step; an error from it stops the commit there, as a crash would.
func (st *Staged) Commit(p Plan, between func(step string) error) error {
	if err := st.usable(); err != nil {
		return err
	}
	p, err := st.prepare(p)
	if err != nil {
		return errors.Join(err, st.Discard())
	}
	if between == nil {
		between = func(string) error { return nil }
	}
	if err := st.run(p, between); err != nil {
		return err
	}
	st.done = true
	return nil
}

// prepare applies Expired, then validates the plan.
func (st *Staged) prepare(p Plan) (Plan, error) {
	p, err := st.dropExpired(p)
	if err != nil {
		return Plan{}, refusef("dropping expired entries: %w", err)
	}
	return p, st.validate(p)
}

// dropExpired takes every entry Expired names out of the plan, discards its
// staged copy and deletes the local path instead.
func (st *Staged) dropExpired(p Plan) (Plan, error) {
	out := p
	out.Entries = make([]Entry, 0, len(p.Entries))
	out.Delete = slices.Clone(p.Delete)
	for _, e := range p.Entries {
		if st.a.o.Expired == nil || !st.a.o.Expired(e.Path) {
			out.Entries = append(out.Entries, e)
			continue
		}
		if err := st.a.root.Remove(st.stagedRel(e.Path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return Plan{}, err
		}
		if !slices.Contains(out.Delete, e.Path) {
			out.Delete = append(out.Delete, e.Path)
		}
	}
	return out, nil
}

// checkEntry refuses an entry of a type, mode or target no unit may hold.
func checkEntry(e Entry) error {
	if e.Mode&^0o777 != 0 {
		return refusef("%q: mode %o", e.Path, e.Mode)
	}
	switch e.Type {
	case EntryDir:
	case EntryFile:
		if e.Size < 0 {
			return refusef("%q: size %d", e.Path, e.Size)
		}
	case EntryLink:
		s := strings.Split(e.Path, "/")
		if len(s) < 4 || s[0] != sitesDirName || !ids.ValidID(s[1]) || s[2] != "files" {
			return refusef("%q: a link outside a site's files/", e.Path)
		}
		if e.Target == "" || strings.ContainsRune(e.Target, 0) {
			return refusef("%q: link target %q", e.Path, e.Target)
		}
	case EntryIndex:
		if !IsIndexPath(e.Path) || !ids.ValidID(e.Site) {
			return refusef("%q: an index entry outside the index folders, or to %q", e.Path, e.Site)
		}
	default:
		return refusef("%q: entry type %q", e.Path, e.Type)
	}
	return nil
}

// checkMetaWrite refuses a meta write that is not a meta of this site: an
// unreadable meta is never written.
func (st *Staged) checkMetaWrite(mw *MetaWrite) error {
	if mw.Absent {
		if len(mw.Bytes) != 0 {
			return refusef("a meta removal with bytes")
		}
		return nil
	}
	if mw.Mode&^0o777 != 0 {
		return refusef("meta mode %o", mw.Mode)
	}
	m, err := DecodeMeta(mw.Bytes)
	if err != nil {
		return refusef("the meta does not parse: %v", err)
	}
	if m.ID != st.site {
		return refusef("the meta of site %q names %q", st.site, m.ID)
	}
	return nil
}

// Parent states the validation caches.
const (
	parentReal    = iota + 1 // an existing real directory
	parentMissing            // created when needed
	parentPlanned            // no directory now; the plan itself says what it is
)

// parentCheck walks the parents of the paths a plan touches.
type parentCheck struct {
	a       *Applier
	planned map[string]EntryType
	state   map[string]int
}

// check reports whether every parent of rel is an existing real directory.
// A missing parent ends the walk (false), and so does one that is no
// directory but an entry of the plan: the plan makes it a directory first,
// or it is the non-directory the plan wants, which a deletion below it finds
// already satisfied (a plan resumed after its type change). Any other parent
// that is no real directory refuses the plan.
func (c *parentCheck) check(rel string) (bool, error) {
	for i := 0; i < len(rel); i++ {
		if rel[i] != '/' {
			continue
		}
		p := rel[:i]
		s, ok := c.state[p]
		if !ok {
			fi, err := c.a.root.Lstat(p)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				s = parentMissing
			case err != nil:
				return false, refusef("%q: %w", p, err)
			case realDir(fi):
				s = parentReal
			case c.planned[p] != "":
				s = parentPlanned
			default:
				return false, refusef("%q: its parent %q is no real directory", rel, p)
			}
			c.state[p] = s
		}
		if s != parentReal {
			return false, nil
		}
	}
	return true, nil
}

// validate checks the whole plan against the tree before anything is
// written.
func (st *Staged) validate(p Plan) error {
	a := st.a
	if p.Unit != st.unit {
		return refusef("a plan for %q staged as %q", p.Unit, st.unit)
	}
	if st.site == "" {
		if p.Site != "" || p.Strict != nil || p.Final != nil || p.Untrust || p.Trust != nil {
			return refusef("%q is no site unit: its plan has no meta and no trust marker", st.unit)
		}
	} else if p.Site != st.site {
		return refusef("plan site %q for unit %q", p.Site, st.unit)
	}
	// An index unit is one link: its plan holds that index entry or nothing,
	// never a plain folder or file at an index path (a folder there would
	// hold a meta.json the lookups read).
	if rel, ok := strings.CutPrefix(st.unit, "index/"); ok {
		if len(p.Entries) > 1 || len(p.Entries) == 1 && (p.Entries[0].Path != rel || p.Entries[0].Type != EntryIndex) {
			return refusef("index unit %q holds only its index entry", st.unit)
		}
	}
	for _, mw := range []*MetaWrite{p.Strict, p.Final} {
		if mw != nil {
			if err := st.checkMetaWrite(mw); err != nil {
				return err
			}
		}
	}
	if t := p.Trust; t != nil {
		switch {
		case t.Path != st.trustRel() || t.Type != EntryFile || t.Mode&^0o777 != 0:
			return refusef("trust entry %q of type %q", t.Path, t.Type)
		case p.Final == nil || p.Final.Absent:
			return refusef("the trust marker comes only with a final meta")
		case p.Untrust:
			return refusef("a plan that both removes and creates the trust marker")
		}
	}

	planned := make(map[string]EntryType, len(p.Entries))
	paths := make([]string, 0, len(p.Entries))
	for _, e := range p.Entries {
		if err := st.pathOK(e.Path); err != nil {
			return err
		}
		if _, dup := planned[e.Path]; dup {
			return refusef("%q twice", e.Path)
		}
		if err := checkEntry(e); err != nil {
			return err
		}
		planned[e.Path] = e.Type
		paths = append(paths, e.Path)
	}
	sort.Strings(paths)
	below := func(dir string) bool { // whether an entry lies below dir
		i := sort.SearchStrings(paths, dir+"/")
		return i < len(paths) && strings.HasPrefix(paths[i], dir+"/")
	}
	for _, e := range p.Entries {
		if e.Type != EntryDir && below(e.Path) {
			return refusef("entries below %q, which is no directory", e.Path)
		}
	}
	for _, d := range p.Delete {
		if err := st.pathOK(d); err != nil {
			return err
		}
		if _, both := planned[d]; both || below(d) {
			return refusef("%q is deleted and kept", d)
		}
	}

	pc := &parentCheck{a: a, planned: planned, state: map[string]int{}}
	touched := slices.Concat(paths, p.Delete)
	if p.Strict != nil || p.Final != nil {
		touched = append(touched, st.metaRel())
	}
	if p.Untrust || p.Trust != nil {
		touched = append(touched, st.trustRel())
	}
	for _, rel := range touched {
		if _, err := pc.check(rel); err != nil {
			return err
		}
	}

	// A file with no staged copy keeps its bytes: only its mode may change.
	for _, e := range p.Entries {
		if e.Type != EntryFile {
			continue
		}
		sf, err := a.root.Lstat(st.stagedRel(e.Path))
		if err == nil {
			if !sf.Mode().IsRegular() || sf.Size() != e.Size {
				return refusef("%q: the staged copy is not the entry", e.Path)
			}
			continue
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return refusef("%q: %w", e.Path, err)
		}
		in, err := pc.check(e.Path)
		if err != nil {
			return err
		}
		var lf fs.FileInfo
		if in {
			lf, err = a.root.Lstat(e.Path)
		}
		if !in || err != nil || !lf.Mode().IsRegular() || lf.Size() != e.Size || lf.ModTime().UnixNano() != e.Mtime {
			return refusef("%q has no staged copy and differs locally", e.Path)
		}
	}
	return nil
}

// run commits a validated plan, from plan.json on.
func (st *Staged) run(p Plan, between func(string) error) error {
	a := st.a
	if err := st.writePlan(p); err != nil {
		return fmt.Errorf("apply %s: plan: %w", st.unit, err)
	}
	if err := between(stepPlan); err != nil {
		return err
	}

	// 1. strict: the strictest meta lands, the marker goes. Each tightening
	// is attempted whatever came of the other, so a marker that
	// will not go never keeps a lock out; either failing keeps the plan.
	var tighten []error
	if p.Strict != nil {
		if err := st.writeMeta(p.Strict); err != nil {
			tighten = append(tighten, fmt.Errorf("strict meta: %w", err))
		}
	}
	if p.Untrust {
		if err := st.removeMarker(); err != nil {
			tighten = append(tighten, fmt.Errorf("untrust: %w", err))
		}
	}
	if err := errors.Join(tighten...); err != nil {
		return fmt.Errorf("apply %s: %w", st.unit, err)
	}
	if err := between(stepStrict); err != nil {
		return err
	}

	// 2a. files, parents first.
	entries := slices.Clone(p.Entries)
	sort.Slice(entries, func(i, j int) bool { return entries[i].Path < entries[j].Path })
	touched, known := map[string]bool{}, map[string]bool{}
	for _, e := range entries {
		if err := st.place(e, touched, known); err != nil {
			return fmt.Errorf("apply %s: %q: %w", st.unit, e.Path, err)
		}
	}
	if err := between(stepFiles); err != nil {
		return err
	}

	// 2b. deletions, deepest first; then every directory's exact mode, and
	// all of it durable before a final meta may loosen anything.
	dels := slices.Clone(p.Delete)
	sortDeepestFirst(dels)
	known = map[string]bool{}
	for _, d := range dels {
		if err := st.remove(d, touched, known); err != nil {
			return fmt.Errorf("apply %s: delete %q: %w", st.unit, d, err)
		}
	}
	var dirs []string
	for _, e := range entries {
		if e.Type == EntryDir {
			dirs = append(dirs, e.Path)
		}
	}
	sortDeepestFirst(dirs)
	for _, d := range dirs {
		e := entries[sort.Search(len(entries), func(i int) bool { return entries[i].Path >= d })]
		fi, err := a.root.Lstat(d)
		if err != nil {
			return fmt.Errorf("apply %s: %q: %w", st.unit, d, err)
		}
		if !realDir(fi) {
			return fmt.Errorf("apply %s: %q is no longer a directory", st.unit, d)
		}
		if fi.Mode().Perm() != fs.FileMode(e.Mode) {
			if err := a.root.Chmod(d, fs.FileMode(e.Mode)); err != nil {
				return fmt.Errorf("apply %s: %q: %w", st.unit, d, err)
			}
			touched[d] = true
		}
	}
	if err := a.syncDirs(touched); err != nil {
		return fmt.Errorf("apply %s: sync: %w", st.unit, err)
	}
	if err := between(stepDeletions); err != nil {
		return err
	}

	// 3. final: the writer's meta, then the trust marker.
	if p.Final != nil {
		if err := st.writeMeta(p.Final); err != nil {
			return fmt.Errorf("apply %s: final meta: %w", st.unit, err)
		}
		if p.Final.Absent {
			// What this node wrote of its databases while it was the writer is
			// the site's too, as in Store.Delete.
			for _, d := range []string{dbdump.Dir, dbdump.PendingDir} {
				if err := a.removeTree(d + "/" + st.site); err != nil {
					return fmt.Errorf("apply %s: %w", st.unit, err)
				}
			}
		}
	}
	if p.Trust != nil {
		if err := st.createTrust(*p.Trust); err != nil {
			return fmt.Errorf("apply %s: trust: %w", st.unit, err)
		}
	}
	if err := between(stepFinal); err != nil {
		return err
	}

	if err := st.removeEmptyFolders(); err != nil {
		return fmt.Errorf("apply %s: %w", st.unit, err)
	}
	return a.root.RemoveAll(st.dir)
}

// sortDeepestFirst orders paths so that every path comes before its parents.
func sortDeepestFirst(paths []string) {
	sort.Slice(paths, func(i, j int) bool {
		di, dj := strings.Count(paths[i], "/"), strings.Count(paths[j], "/")
		if di != dj {
			return di > dj
		}
		return paths[i] > paths[j]
	})
}

// writePlan makes the plan durable, after the staged copies it names: this
// is the commit point.
func (st *Staged) writePlan(p Plan) error {
	a := st.a
	for _, e := range p.Entries {
		if e.Type != EntryFile {
			continue
		}
		rel := st.stagedRel(e.Path)
		if _, err := a.root.Lstat(rel); errors.Is(err, fs.ErrNotExist) {
			continue // already moved into place by an earlier run
		} else if err != nil {
			return err
		}
		if err := syncFile(a.root, rel); err != nil {
			return err
		}
	}
	b, err := json.Marshal(stagedPlan{Roots: st.roots, Plan: p})
	if err != nil {
		return err
	}
	tmp, err := st.writeTemp(planTemp, b)
	if err != nil {
		return err
	}
	if err := applyRename(a.root, tmp, st.dir+"/"+planFile); err != nil {
		return err
	}
	if err := syncDir(a.root, st.dir); err != nil {
		return err
	}
	return syncDir(a.root, a.o.StagingRel)
}

// writeTemp writes b durably to name in the staging folder.
func (st *Staged) writeTemp(name string, b []byte) (string, error) {
	rel := st.dir + "/" + name
	f, err := st.a.root.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return "", err
	}
	_, err = f.Write(b)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	return rel, nil
}

// caddyDirName is Caddy's storage below the data dir. A follower holds the
// writer's keys there (one unit each) and makes its folders as Caddy's
// file_system does: 0700, and gone once a deletion leaves them empty.
const caddyDirName = "caddy"

// ensureParents makes every parent of rel a real directory: a missing one is
// created (0700 under cluster/ and below caddy/, else 0755), and one that
// exists must be a directory and no link. touched hears the folders that
// changed; known caches the parents found real (either may be nil). The
// caller holds treeMu.
func (a *Applier) ensureParents(rel string, touched, known map[string]bool) error {
	for i := 0; i < len(rel); i++ {
		if rel[i] != '/' {
			continue
		}
		p := rel[:i]
		if known[p] {
			continue
		}
		fi, err := a.root.Lstat(p)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			mode := fs.FileMode(0o755)
			if under(p, "cluster") || strings.HasPrefix(p, caddyDirName+"/") {
				mode = 0o700
			}
			if err := a.root.Mkdir(p, mode); err != nil {
				return err
			}
			if err := a.root.Chmod(p, mode); err != nil { // the umask's
				return err
			}
			if touched != nil {
				touched[path.Dir(p)] = true
			}
		case err != nil:
			return err
		case !realDir(fi):
			return fmt.Errorf("%q is no real directory", p)
		}
		if known != nil {
			known[p] = true
		}
	}
	return nil
}

// parentsReal reports whether every parent of rel is an existing real
// directory. A path below a missing parent, a link or a file is not in this
// tree. known caches the parents found real (nil: no cache).
func (a *Applier) parentsReal(rel string, known map[string]bool) (bool, error) {
	for i := 0; i < len(rel); i++ {
		if rel[i] != '/' {
			continue
		}
		p := rel[:i]
		if known[p] {
			continue
		}
		fi, err := a.root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !realDir(fi) {
			return false, nil
		}
		if known != nil {
			known[p] = true
		}
	}
	return true, nil
}

// removeEntry removes what is at rel: a real directory with all below it, a
// link (or junction) as itself, never what it points at. The caller makes
// rel's folder writable (widen).
func (a *Applier) removeEntry(rel string, fi fs.FileInfo) error {
	if realDir(fi) {
		return a.removeTree(rel)
	}
	return a.root.Remove(rel)
}

// removeTree removes the real directory rel and everything below it, bottom
// up. Each folder is made writable for its owner on the way: a follower runs
// as an ordinary user, and a 0555 folder inside would stop a plain RemoveAll.
// Every entry is Lstat-ed; a link (or junction) is removed as itself and
// never followed.
func (a *Applier) removeTree(rel string) error {
	fi, err := a.root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !realDir(fi) {
		return a.root.Remove(rel)
	}
	if perm := fi.Mode().Perm(); perm&0o700 != 0o700 {
		if err := a.root.Chmod(rel, perm|0o700); err != nil {
			return err
		}
	}
	f, err := a.root.Open(rel)
	if err != nil {
		return err
	}
	names, err := f.Readdirnames(-1)
	f.Close()
	if err != nil {
		return err
	}
	for _, n := range names {
		if err := a.removeTree(rel + "/" + n); err != nil {
			return err
		}
	}
	if err := a.root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// widen makes the folder dir writable for its owner for one removal or
// creation in it, when it is a real directory inside the unit's roots that
// its owner cannot write: a follower runs as an ordinary user, and a folder
// the writer keeps at 0555 would refuse the change. It returns how to put
// the folder's mode back; the deletions step's mode pass sets every planned
// folder's own mode afterwards anyway. A folder outside the roots, below a
// parent that is no real directory, or no real directory itself, is left
// alone.
func (st *Staged) widen(dir string) (restore func() error, err error) {
	a := st.a
	restore = func() error { return nil }
	if !st.inRoots(dir) {
		return restore, nil
	}
	in, err := a.parentsReal(dir, nil)
	if err != nil || !in {
		return restore, err
	}
	fi, err := a.root.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return restore, nil
	}
	if err != nil {
		return restore, err
	}
	perm := fi.Mode().Perm()
	if !realDir(fi) || perm&0o700 == 0o700 {
		return restore, nil
	}
	if err := a.root.Chmod(dir, perm|0o700); err != nil {
		return restore, err
	}
	return func() error {
		fi, err := a.root.Lstat(dir)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !realDir(fi) {
			return nil
		}
		return a.root.Chmod(dir, perm)
	}, nil
}

// widened runs fn with dir widened, and puts its mode back after.
func (st *Staged) widened(dir string, fn func() error) error {
	restore, err := st.widen(dir)
	if err != nil {
		return err
	}
	err = fn()
	return errors.Join(err, restore())
}

// dirEmpty reports whether the directory rel has no entries.
func (a *Applier) dirEmpty(rel string) (bool, error) {
	f, err := a.root.Open(rel)
	if err != nil {
		return false, err
	}
	defer f.Close()
	names, err := f.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	return len(names) == 0, err
}

// place makes the tree hold e. A directory stays writable for its owner
// until the deletions are done (its exact mode is set then), so a 0555
// folder still takes its children.
func (st *Staged) place(e Entry, touched, known map[string]bool) error {
	a := st.a
	a.treeMu.Lock()
	defer a.treeMu.Unlock()
	if err := a.ensureParents(e.Path, touched, known); err != nil {
		return err
	}
	cur, err := a.root.Lstat(e.Path)
	exists := err == nil
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	parent := path.Dir(e.Path)
	mode := fs.FileMode(e.Mode)
	switch e.Type {
	case EntryDir:
		if exists && !realDir(cur) {
			if err := st.widened(parent, func() error { return a.removeEntry(e.Path, cur) }); err != nil {
				return err
			}
			exists = false
		}
		mode |= 0o700
		if !exists {
			if err := a.root.Mkdir(e.Path, mode); err != nil {
				return err
			}
			touched[parent] = true
		}
		if !exists || cur.Mode().Perm() != mode {
			if err := a.root.Chmod(e.Path, mode); err != nil {
				return err
			}
			touched[e.Path] = true
		}
	case EntryFile:
		staged := st.stagedRel(e.Path)
		sf, err := a.root.Lstat(staged)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err != nil {
			// No staged copy: validation found the local file equal, or an
			// earlier run already moved it in. Only the mode may change.
			if !exists || !cur.Mode().IsRegular() || cur.Size() != e.Size || cur.ModTime().UnixNano() != e.Mtime {
				return errors.New("no staged copy, and the local file is not the entry")
			}
			if cur.Mode().Perm() != mode {
				return a.root.Chmod(e.Path, mode)
			}
			return nil
		}
		if !sf.Mode().IsRegular() {
			return errors.New("the staged copy is no regular file")
		}
		// Mode and time go on the staged copy first: the rename keeps both,
		// so a crash right after it leaves the file as planned.
		mt := time.Unix(0, e.Mtime)
		if err := a.root.Chmod(staged, mode); err != nil {
			return err
		}
		if err := a.root.Chtimes(staged, mt, mt); err != nil {
			return err
		}
		if exists && !cur.Mode().IsRegular() {
			if err := st.widened(parent, func() error { return a.removeEntry(e.Path, cur) }); err != nil {
				return err
			}
		}
		if err := applyRename(a.root, staged, e.Path); err != nil {
			return err
		}
		touched[parent] = true
		if err := a.root.Chmod(e.Path, mode); err != nil {
			return err
		}
		return a.root.Chtimes(e.Path, mt, mt)
	case EntryLink:
		if exists && linkLike(cur.Mode()) {
			if t, err := a.root.Readlink(e.Path); err == nil && t == e.Target {
				return nil
			}
		}
		if exists {
			if err := st.widened(parent, func() error { return a.removeEntry(e.Path, cur) }); err != nil {
				return err
			}
		}
		if err := a.root.Symlink(e.Target, e.Path); err != nil {
			return err
		}
		touched[parent] = true
	case EntryIndex:
		if exists && linkLike(cur.Mode()) {
			if t, err := a.root.Readlink(e.Path); err == nil && indexSiteOf(t) == e.Site {
				return nil
			}
		}
		if exists {
			if err := st.widened(parent, func() error { return a.removeEntry(e.Path, cur) }); err != nil {
				return err
			}
		}
		// The follower's own link: a Windows junction holds an absolute path.
		abs := filepath.Join(a.dir, filepath.FromSlash(e.Path))
		if err := makeLink(abs, indexLinkTarget(e.Path, e.Site), filepath.Join(a.dir, sitesDirName, e.Site)); err != nil {
			return err
		}
		touched[parent] = true
	}
	return nil
}

// remove deletes rel: a file or link as itself, a directory only once it is
// empty (what is left below it is something no plan names). A path below a
// parent that is no real directory is not in this tree any more and is left
// alone: a deletion never goes through a link.
func (st *Staged) remove(rel string, touched, known map[string]bool) error {
	a := st.a
	in, err := a.parentsReal(rel, known)
	if err != nil || !in {
		return err
	}
	fi, err := a.root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if realDir(fi) {
		empty, err := a.dirEmpty(rel)
		if err != nil || !empty {
			return err
		}
	}
	err = st.widened(path.Dir(rel), func() error {
		if err := a.root.Remove(rel); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	// A removed folder is made durable by flushing its parent; there is
	// nothing left of it to flush.
	delete(known, rel)
	delete(touched, rel)
	touched[path.Dir(rel)] = true
	return nil
}

// removeMarker removes the site's trust marker, durably.
func (st *Staged) removeMarker() error {
	a := st.a
	rel := st.trustRel()
	in, err := a.parentsReal(rel, nil)
	if err != nil || !in {
		return err
	}
	fi, err := a.root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := st.widened(path.Dir(rel), func() error { return a.removeEntry(rel, fi) }); err != nil {
		return err
	}
	return syncDir(a.root, path.Dir(rel))
}

// writeMeta writes or removes the site's meta.json, durably: a temp file in
// staging, renamed into place, then its mode and time.
func (st *Staged) writeMeta(mw *MetaWrite) error {
	a := st.a
	rel := st.metaRel()
	if mw.Absent {
		in, err := a.parentsReal(rel, nil)
		if err != nil || !in {
			return err
		}
		fi, err := a.root.Lstat(rel)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := a.removeEntry(rel, fi); err != nil {
			return err
		}
		return syncDir(a.root, path.Dir(rel))
	}
	mode, mt := fs.FileMode(mw.Mode), time.Unix(0, mw.Mtime)
	tmp, err := st.writeTemp(metaTemp, mw.Bytes)
	if err != nil {
		return err
	}
	if err := a.root.Chmod(tmp, mode); err != nil {
		return err
	}
	if err := a.root.Chtimes(tmp, mt, mt); err != nil {
		return err
	}
	touched := map[string]bool{path.Dir(rel): true}
	err = func() error {
		a.treeMu.Lock()
		defer a.treeMu.Unlock()
		if err := a.ensureParents(rel, touched, nil); err != nil {
			return err
		}
		if fi, err := a.root.Lstat(rel); err == nil && !fi.Mode().IsRegular() {
			if err := a.removeEntry(rel, fi); err != nil {
				return err
			}
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return applyRename(a.root, tmp, rel)
	}()
	if err != nil {
		return err
	}
	if err := a.root.Chmod(rel, mode); err != nil {
		return err
	}
	if err := a.root.Chtimes(rel, mt, mt); err != nil {
		return err
	}
	if err := syncFile(a.root, rel); err != nil {
		return err
	}
	return a.syncDirs(touched)
}

// createTrust creates the site's empty trust marker as e, durably.
func (st *Staged) createTrust(e Entry) error {
	a := st.a
	touched := map[string]bool{path.Dir(e.Path): true}
	err := func() error {
		a.treeMu.Lock()
		defer a.treeMu.Unlock()
		if err := a.ensureParents(e.Path, touched, nil); err != nil {
			return err
		}
		fi, err := a.root.Lstat(e.Path)
		exists := err == nil
		switch {
		case exists && fi.Mode().IsRegular():
			return nil // already there
		case !exists && !errors.Is(err, fs.ErrNotExist):
			return err
		}
		return st.widened(path.Dir(e.Path), func() error {
			if exists {
				if err := a.removeEntry(e.Path, fi); err != nil {
					return err
				}
			}
			f, err := a.root.OpenFile(e.Path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if err != nil {
				return err
			}
			return f.Close()
		})
	}()
	if err != nil {
		return err
	}
	mt := time.Unix(0, e.Mtime)
	if err := a.root.Chmod(e.Path, fs.FileMode(e.Mode)); err != nil {
		return err
	}
	if err := a.root.Chtimes(e.Path, mt, mt); err != nil {
		return err
	}
	return a.syncDirs(touched)
}

// removeEmptyFolders removes the unit's site folder, or its path-index host
// folder, once the unit left it empty; and for a Caddy key (a root below
// caddy/), every folder of the key's path the unit left empty, deepest
// first, up to but never including caddy/ itself, as Caddy's file_system
// does. It never goes through
// a link: a folder is looked at only while every folder above it is real.
func (st *Staged) removeEmptyFolders() error {
	a := st.a
	var folders []string
	var chains [][]string // per Caddy key: its folders below caddy/, deepest first
	for _, r := range st.roots {
		s := strings.Split(r, "/")
		switch {
		case len(s) >= 3 && (s[0] == sitesDirName || s[0] == pathIndex):
			if f := s[0] + "/" + s[1]; !slices.Contains(folders, f) {
				folders = append(folders, f)
			}
		case len(s) >= 3 && s[0] == caddyDirName:
			var chain []string
			for d := path.Dir(r); d != caddyDirName; d = path.Dir(d) {
				chain = append(chain, d)
			}
			chains = append(chains, chain)
		}
	}
	a.treeMu.Lock()
	defer a.treeMu.Unlock()
	for _, f := range folders {
		if _, err := a.removeIfEmpty(f); err != nil {
			return err
		}
	}
	for _, chain := range chains {
		for _, f := range chain {
			in, err := a.parentsReal(f, nil)
			if err != nil {
				return err
			}
			if !in {
				continue // a folder above is missing or no real folder: judge that one
			}
			gone, err := a.removeIfEmpty(f)
			if err != nil {
				return err
			}
			if !gone {
				break // it holds something, so every folder above does
			}
		}
	}
	return nil
}

// removeIfEmpty removes the folder f when it is a real, empty directory,
// durably. gone reports whether f is not there any more (removed now or
// before); a link, a file or a folder that holds something stays. The
// caller holds treeMu.
func (a *Applier) removeIfEmpty(f string) (gone bool, err error) {
	fi, err := a.root.Lstat(f)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !realDir(fi) {
		return false, nil
	}
	empty, err := a.dirEmpty(f)
	if err != nil || !empty {
		return false, err
	}
	if err := a.root.Remove(f); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, err
	}
	return true, syncDir(a.root, path.Dir(f))
}

// Resume finishes every staged plan, each from its start (every step is
// idempotent, and Expired is judged again now), and removes every staging
// without one: its plan was never committed, so the tree was not touched. It
// returns the units it finished. A plan that no longer validates is
// discarded, safely: every step it got to left the tree at least as strict
// as before. Run it before the first Stage.
func (a *Applier) Resume() ([]string, error) {
	names, err := a.stagingDirs()
	if err != nil {
		return nil, err
	}
	var done []string
	var errs []error
	for _, n := range names {
		unit, err := a.resume(n)
		if err != nil {
			errs = append(errs, fmt.Errorf("store: resume staging %s: %w", n, err))
			continue
		}
		if unit != "" {
			done = append(done, unit)
		}
	}
	sort.Strings(done)
	return done, errors.Join(errs...)
}

// resume finishes the staging folder name; "" when it held no plan.
func (a *Applier) resume(name string) (string, error) {
	dir := a.o.StagingRel + "/" + name
	fi, err := a.root.Lstat(dir)
	if err != nil {
		return "", err
	}
	if !realDir(fi) {
		return "", a.removeEntry(dir, fi)
	}
	b, err := a.root.ReadFile(dir + "/" + planFile)
	if errors.Is(err, fs.ErrNotExist) {
		return "", a.root.RemoveAll(dir)
	}
	if err != nil {
		return "", err
	}
	var sp stagedPlan
	if err := json.Unmarshal(b, &sp); err != nil {
		return "", errors.Join(refusef("unreadable plan: %v", err), a.root.RemoveAll(dir))
	}
	if key, _, _ := strings.Cut(name, "-"); key != unitKey(sp.Plan.Unit) {
		return "", errors.Join(refusef("staging %s holds a plan for another unit", name), a.root.RemoveAll(dir))
	}
	st, err := a.handle(sp.Plan.Unit, sp.Roots)
	if err != nil {
		return "", errors.Join(err, a.root.RemoveAll(dir))
	}
	st.dir = dir
	if err := st.Commit(sp.Plan, nil); err != nil {
		return "", err
	}
	return sp.Plan.Unit, nil
}

// syncDirs flushes every folder in dirs.
func (a *Applier) syncDirs(dirs map[string]bool) error {
	names := make([]string, 0, len(dirs))
	for d := range dirs {
		names = append(names, d)
	}
	sort.Strings(names)
	for _, d := range names {
		if err := syncDir(a.root, d); err != nil {
			return err
		}
	}
	return nil
}

// syncFile flushes the file rel.
func syncFile(r *os.Root, rel string) error {
	flag := os.O_RDONLY
	if runtime.GOOS == "windows" {
		flag = os.O_WRONLY // FlushFileBuffers needs write access there
	}
	f, err := r.OpenFile(rel, flag, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// syncDir flushes the folder rel, so the names created, renamed or removed
// in it are durable. A folder that is gone has nothing to flush: another
// unit's empty-folder removal may have taken it, and that removal flushed
// its parent. Windows (a development platform) cannot flush a folder, and
// some file systems refuse to.
func syncDir(r *os.Root, rel string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := r.Open(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	return err
}
