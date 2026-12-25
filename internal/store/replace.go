package store

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/abuse"
	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/fsx"
)

// A replace upload stages under the store's tmp/ directory — the one the zip
// spool already uses, on the same volume as sites/ — as
// tmp/replace-<viewID>-<random>. Nothing is written inside the site folder
// while the upload streams, so a Delete of the site cannot race a staging
// writer. Commit moves the whole staging directory into the site folder, as
// <site>/.replace-commit-<random>, under the site lock and only once it knows
// the site still exists; a crash in the middle of a commit is the only thing
// that leaves one of those behind.
const (
	tmpDirName           = "tmp"
	replaceTmpPrefix     = "replace-"
	replaceStagingPrefix = ".replace-"
	replaceCommitPrefix  = ".replace-commit-"
)

// staleStagingAge is how old an upload's temp file or staging directory must be
// before SweepTmp treats it as left behind by a crash; one that another process
// still writes into is younger than that (one request must finish within the
// public server's 10-minute read timeout).
const staleStagingAge = time.Hour

// ErrReplaceBusy is BeginReplace refusing a second replacement of a site while
// one is still in flight. Each stages up to the site's full cap on the data
// volume, so overlapping replaces of one site must not pile up.
var ErrReplaceBusy = errors.New("another replace or atomic upload of this site is still running")

var (
	errReplaceFinished = errors.New("this replacement was already committed or aborted")
	errReplaceFailed   = errors.New("this replacement had a failed write and cannot be committed")
)

// ErrWouldHold is Commit refusing files the abuse guard would hold the site
// for, when the replacement was told to refuse them (RefuseHeld).
var ErrWouldHold = errors.New("the site would be held for review for these files")

// Replacement stages a replace-all upload. What is written to it counts
// against the site's caps on its own — the content it replaces is going away —
// beside the site's repository, and nothing the site serves changes until
// Commit. A failed upload is Aborted and the site stays exactly as it was.
type Replacement struct {
	s        *Store
	site     *Site
	dir      string
	root     *os.Root
	used     int64
	count    int
	maxBytes int64
	maxFiles int
	// account is ByteCap's: the owner's account cap set maxBytes, and a
	// refusal is ErrAccountFull. gitBytes is the repository, which stays.
	account  bool
	gitBytes int64
	// failed records that a write returned an error: whatever the caller does
	// next, a replacement missing a file is never committed.
	failed   bool
	finished bool
	// pending are the staged files the abuse guard had hits on, one per
	// path, as they will be committed. Their verdict is applied in Commit,
	// under the site lock, before any of them moves in.
	pending []abuse.Result
	// guard, when set, is asked in Commit, under the site lock, with
	// meta.json as it is then; an error refuses the commit (see Guard).
	guard func(Meta) error
	// refuseHeld has Commit refuse what the abuse guard would hold the site
	// for (see RefuseHeld).
	refuseHeld bool
	// until, when set, is how long Commit waits for the site lock before it
	// answers errLockWait; end, when set, is its last step, still under that
	// lock (see CommitEndingTest).
	until time.Time
	end   func(*op) error
	// cleared and placed are how far Commit came (see Cleared); moved says that
	// the staged files left tmp/, so there is nothing left to try again with.
	moved, cleared, placed bool
	// merge makes this an atomic upload (BeginMerge): Commit adds the staged
	// files to the content and overwrites the ones they name, instead of
	// replacing it. order is the staged paths in the order they first came,
	// which is the order Commit moves them in.
	merge bool
	order []string
	seen  map[string]bool
	// dumps is the folder below tmp/ that SaveDump stages in, "" for none.
	dumps string
}

// Guard has Commit ask fn, under the site lock and with meta.json as it is
// at that moment, whether the replacement may still go in; an error from fn
// refuses the commit and leaves the site as it was. For a replace that
// decided something long before it lands — a restore's site type, owner and
// the caller's standing, checked again after its snapshot was taken.
func (r *Replacement) Guard(fn func(Meta) error) { r.guard = fn }

// RefuseHeld has Commit answer ErrWouldHold for files the abuse guard would
// hold the site for, and leave the site as it was, without a lock. It is for
// files copied from another site of the same owner: the evidence is there,
// and what this site shows its visitors is not what the guard objects to. The
// decision is logged. Every other verdict applies as it does to an upload.
func (r *Replacement) RefuseHeld() { r.refuseHeld = true }

// Cleared and Placed say what a Commit that failed left behind: until Cleared
// the site has all its old files, from Placed on all the new ones, and in
// between it can be incomplete. They are about a replacement; an atomic upload
// reports neither.
func (r *Replacement) Cleared() bool { return r.cleared }

// Placed: see Cleared.
func (r *Replacement) Placed() bool { return r.placed }

// stagedGuard scans a replacement's files as they stage and keeps the
// results with hits for Commit. Nothing staged is visible, so nothing is
// settled here.
type stagedGuard struct{ r *Replacement }

func (g stagedGuard) scan(rel string) *abuse.Scan { return g.r.s.newScan(rel) }

// commit runs fn as it is: the staging folder is below tmp/, node-local; the
// replacement's Commit is the change.
func (g stagedGuard) commit(fn func() error) error { return fn() }

// cut never stops a staged file: the staging folder holds no site lock.
func (g stagedGuard) cut() error { return nil }

func (g stagedGuard) settle(res abuse.Result) error {
	// A path staged twice is committed with its last content: drop what the
	// earlier write found.
	g.r.pending = slices.DeleteFunc(g.r.pending, func(p abuse.Result) bool { return p.Path == res.Path })
	if len(res.Hits) > 0 {
		g.r.pending = append(g.r.pending, res)
	}
	return nil
}

func (s *Store) tmpDir() string { return filepath.Join(s.root, tmpDirName) }

// claimReplace marks a replacement of viewID as in flight; it reports false
// when one already is.
func (s *Store) claimReplace(viewID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.replacing[viewID] {
		return false
	}
	s.replacing[viewID] = true
	return true
}

func (s *Store) releaseReplace(viewID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.replacing, viewID)
}

// BeginReplace starts a replacement of site's content. Only one replacement
// of a site may be in flight at a time — each can stage the site's whole cap
// on the data volume — so a second is ErrReplaceBusy until the first is
// committed or aborted.
func (s *Store) BeginReplace(site *Site) (*Replacement, error) {
	return s.beginStaged(site, false)
}

// BeginMerge starts an atomic upload into site: files staged like a
// replacement's, which Commit adds to the content — overwriting the paths
// they name, keeping every other file — only once all of them arrived, and
// in the order they came, so an update feed uploaded last is never visible
// before the files it names. It shares BeginReplace's one-per-site claim.
func (s *Store) BeginMerge(site *Site) (*Replacement, error) {
	return s.beginStaged(site, true)
}

func (s *Store) beginStaged(site *Site, merge bool) (*Replacement, error) {
	o, err := s.begin()
	if err != nil {
		return nil, err
	}
	defer o.done()
	if !s.claimReplace(site.ViewID) {
		return nil, ErrReplaceBusy
	}
	// Released on every way out that does not hand a Replacement back —
	// an error and a panic alike — or the site would answer 409 until a
	// restart.
	begun := false
	defer func() {
		if !begun {
			s.releaseReplace(site.ViewID)
		}
	}()
	// The content being replaced counts for nothing; the repository stays and
	// shares the byte cap, so the budget is the cap minus its bytes now.
	// Commit checks no bytes: a push that lands while this upload streams can
	// leave the site over its cap, which then refuses the next write. So a
	// folder nobody can read in it is no reason to refuse a replace, which
	// removes it; a merge, which keeps it, needs the whole figure. The content
	// folder itself is kept by both.
	u, err := s.SiteUsage(site)
	if err != nil && (merge || !errors.Is(err, ErrUnreadable) || OwnFolder(err)) {
		return nil, err
	}
	tmp := s.tmpDir()
	if err := os.MkdirAll(tmp, 0o755); err != nil {
		return nil, err
	}
	s.SweepTmp(time.Now())
	// A site's own .replace-* directories — a crashed or failed commit's —
	// count toward no quota. The claim above proves no commit of this site is
	// running, so every one of them goes now, whatever its age: failed
	// commits can never pile up past one.
	removeCommitLeftovers(site.Dir())
	dir, err := os.MkdirTemp(tmp, replaceTmpPrefix+site.ViewID+"-*")
	if err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	s.staging.Store(filepath.Base(dir), nil)
	// A merge's staged files are bounded the same way while they stream —
	// none can be larger than the whole cap — and checked against the live
	// content, and the account as it is then, in Commit.
	maxBytes, account := s.ByteCap(site)
	rep := &Replacement{
		s: s, site: site, dir: dir, root: root,
		maxBytes: maxBytes - u.GitBytes, maxFiles: s.EffMaxFiles(site),
		account: account, gitBytes: u.GitBytes,
		merge: merge, seen: map[string]bool{},
	}
	begun = true
	return rep, nil
}

// commitRename is os.Rename, swappable so a test can make one of Commit's
// renames fail.
var commitRename = os.Rename

// removeCommitLeftovers deletes every .replace-* directory in a site folder
// but a database's swap, which can hold the only copy of its files
// (settleDatabaseSwap). The caller holds the site's one-replace claim.
func removeCommitLeftovers(siteDir string) {
	entries, err := os.ReadDir(siteDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() && strings.HasPrefix(e.Name(), replaceStagingPrefix) && !strings.HasPrefix(e.Name(), DatabaseSwapPrefix) {
			os.RemoveAll(filepath.Join(siteDir, e.Name()))
		}
	}
}

// SaveFile stages one file at relPath, with SaveFile's path and budget rules.
func (r *Replacement) SaveFile(relPath string, rd io.Reader) error {
	if r.finished {
		return errReplaceFinished
	}
	rel, err := CleanRelPath(relPath)
	if err != nil {
		r.failed = true
		return err
	}
	written, existing, err := writeFileIn(r.root, rel, rd, r.used, r.count, r.maxBytes, r.maxFiles, stagedGuard{r})
	if err != nil {
		r.failed = true
		return refusal(err, r.account)
	}
	r.used += written - existing
	if existing == 0 {
		r.count++
	}
	r.staged(rel)
	return nil
}

// staged records rel in the order a merge commits in: where it first came.
func (r *Replacement) staged(rel string) {
	if !r.seen[rel] {
		r.seen[rel] = true
		r.order = append(r.order, rel)
	}
}

// SetMode gives a staged file the permission bits of mode, at most 0755: a
// container site's restore keeps the executables its app installed. Uploads
// never call it (they stage plain files).
func (r *Replacement) SetMode(relPath string, mode fs.FileMode) error {
	if r.finished {
		return errReplaceFinished
	}
	rel, err := CleanRelPath(relPath)
	if err != nil {
		return err
	}
	return r.root.Chmod(rel, mode.Perm()&0o755)
}

// Symlink stages a link at relPath to target, which must be relative and
// stay inside the content tree once resolved from the link's folder (else
// ErrBadPath): a container site's restore keeps the links its app made
// (node_modules/.bin). A link carries no bytes to scan; every file surface
// already refuses to follow one out of a site. None is staged at the top of the
// tree (ErrLinkMove), where the runtime mounts folders and no app can have made
// one.
func (r *Replacement) Symlink(relPath, target string) error {
	if r.finished {
		return errReplaceFinished
	}
	rel, err := CleanRelPath(relPath)
	if err == nil {
		err = CheckFileDepth(rel)
	}
	if err != nil {
		return err
	}
	t := filepath.ToSlash(target)
	if t == "" || filepath.IsAbs(target) || strings.HasPrefix(t, "/") || strings.Contains(t, "\x00") {
		return ErrBadPath
	}
	if res := path.Clean(path.Join(path.Dir(filepath.ToSlash(rel)), t)); res == ".." || strings.HasPrefix(res, "../") {
		return ErrBadPath
	}
	d := filepath.Dir(rel)
	if d != "." {
		if err := r.root.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	dir, err := r.root.OpenRoot(d)
	if err != nil {
		return err
	}
	defer dir.Close()
	// By the folder, not by the path: a link staged before can lead to the top.
	if top, err := sameFolder(r.root, dir); err != nil {
		return err
	} else if top {
		return ErrLinkMove
	}
	return dir.Symlink(target, filepath.Base(rel))
}

// Mkdir stages an empty folder (one a container's app expects to find).
func (r *Replacement) Mkdir(relPath string) error {
	if r.finished {
		return errReplaceFinished
	}
	rel, err := CleanRelPath(relPath)
	if err == nil {
		err = CheckFolderDepth(rel)
	}
	if err != nil {
		return err
	}
	return r.root.MkdirAll(rel, 0o755)
}

// SaveDump stages the dump of one of the content's databases, under the name
// package dbdump gives it: Commit leaves it where the project's next start
// finds it. It counts toward no cap: it goes once it is loaded.
func (r *Replacement) SaveDump(name string, rd io.Reader) error {
	if r.finished {
		return errReplaceFinished
	}
	if r.merge {
		return errors.New("an upload that adds files brings no database")
	}
	if d, ok := dbdump.ParseName(name); !ok || d.Reason != "" {
		return fmt.Errorf("%w: %q is not a dump's name", ErrBadPath, name)
	}
	return r.stageBeside(func(dir string) error {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		_, err = io.Copy(f, rd)
		if err = errors.Join(err, f.Close()); err != nil {
			return err
		}
		return dbdump.Sync(f.Name()) // here, not under the site's lock
	})
}

// SaveNote stages, for a database the content has no dump of, what the site's
// owner is told once the project started: that it runs on files copied while
// it was running. Until then no backup takes them for a good copy.
func (r *Replacement) SaveNote(d dbdump.Entry, text string) error {
	if r.finished {
		return errReplaceFinished
	}
	if r.merge {
		return errors.New("an upload that adds files brings no database")
	}
	return r.stageBeside(func(dir string) error { return dbdump.WriteNote(dir, d, text) })
}

// stageBeside runs write with the folder of what comes with the content and
// is none of it. An error fails the replacement.
func (r *Replacement) stageBeside(write func(dir string) error) (err error) {
	defer func() {
		if err != nil {
			r.failed = true
		}
	}()
	if r.dumps == "" {
		if r.dumps, err = os.MkdirTemp(r.s.tmpDir(), dbdump.TempPrefix+r.site.ViewID+"-*"); err != nil {
			return err
		}
	}
	return write(r.dumps)
}

// ExtractZip stages an archive's files, with ExtractZip's rules.
func (r *Replacement) ExtractZip(ra io.ReaderAt, size int64) error {
	if r.finished {
		return errReplaceFinished
	}
	entries, err := zipEntries(ra, size, r.maxFiles)
	if err != nil {
		r.failed = true
		return err
	}
	r.used, r.count, err = extractEntries(r.root, entries, r.used, r.count, r.maxBytes, r.maxFiles, stagedGuard{r})
	if err != nil {
		r.failed = true
		return refusal(err, r.account)
	}
	for _, e := range entries {
		r.staged(e.rel)
	}
	return nil
}

// Commit swaps the staged files in, all under the site lock, and in an order
// that touches the live content last:
//
//  1. a replacement with a failed write is refused;
//  2. a site whose meta.json is gone (deleted while the upload streamed) is
//     ErrNotFound — its folder is not brought back;
//  3. a site with a folder that cannot be removed, because it is not Sitebin's
//     own and the reclaimer could not change that (SetReclaimer), is
//     ErrReadOnly and stays as it is;
//  4. the staging directory is renamed into the site folder as one unit; if
//     that fails (a mount that cannot rename across), the site is untouched;
//  5. the site's settings name the dumps that came with the upload, and those
//     that waited go (expectDatabases): a start could load them over content
//     they do not belong to;
//  6. only then is the content root emptied — Sitebin's own markers excepted,
//     as ClearFiles does — and each staged entry renamed into it. Should one
//     of those steps fail, the part of the upload not yet in place stays in
//     the site's .replace-commit-* directory (the error names it; the next
//     replace of the site removes it) instead of being thrown away;
//  7. last, the new dumps wait, and only they are named (takeDumps). When a
//     step from 5 on failed, the next start finds a name without its dump and
//     says so.
//
// A running test of the site says between 5 and 6 that a take-over of the other
// version began, and after 6 that no take-over is unfinished any more
// (noteEnding).
//
// The content directory itself is never renamed or replaced: a container
// site's bind mounts point INTO it (files/<folder>), and swapping it would
// leave the running containers on a deleted tree.
func (r *Replacement) Commit() error { return r.finish(r.commit) }

// finish ends the replacement with try, which runs commit. A folder that
// refuses does so before anything is moved, so the staged files are all still
// there the second time (reclaiming). try takes every lock it needs itself:
// nothing is held while the reclaimer works.
func (r *Replacement) finish(try func() error) error {
	if r.finished {
		return errReplaceFinished
	}
	r.finished = true
	// Released last, once the locks are: a new replacement of the site cannot
	// begin until this commit, however it ends, is completely over.
	defer r.s.releaseReplace(r.site.ViewID)
	// Closed before any rename: Windows refuses to move a directory with an
	// open handle, and nothing is written to the staging tree from here on.
	r.root.Close()
	// Whatever happens below, the staging directory does not outlive this;
	// once it has been moved this is a no-op.
	defer r.s.staging.Delete(filepath.Base(r.dir))
	defer os.RemoveAll(r.dir)
	if r.dumps != "" {
		defer os.RemoveAll(r.dumps)
	}
	var first error
	return r.s.reclaiming(r.site, func() error {
		if !r.moved {
			first = try()
		}
		return first
	})
}

// commit is one try of Commit.
func (r *Replacement) commit() error {
	// The commit is an op of its own: the upload streamed outside any.
	o, err := r.s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(r.site.ViewID)
	if !l.lockUntil(r.until) {
		return errLockWait
	}
	defer l.Unlock()

	if r.failed {
		return errReplaceFailed
	}
	meta, err := readMeta(r.site.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return err
	}
	// A replace that began before the operator locked the site must not
	// swap out the content the lock is holding as evidence.
	if meta.Locked != nil {
		return ErrLocked
	}
	if r.guard != nil {
		if err := r.guard(meta); err != nil {
			return err
		}
	}
	if err := r.site.allows(meta); err != nil {
		return err
	}
	// The mode decides where the content lives; take it as it is now, not as
	// it was when the upload began.
	r.site.Meta = meta
	if r.refuseHeld && len(r.pending) > 0 {
		if err := r.s.wouldHold(r.site, r.pending); err != nil {
			return err
		}
	}
	if r.merge {
		return r.commitMerge(&o)
	}
	root, err := r.s.openContent(r.site)
	if err != nil {
		return err
	}
	defer root.Close()
	// Before the verdict, which would hold the site for files it never got.
	if err := o.change(func() error { return checkClear(root, r.site) }); err != nil {
		return err
	}
	if err := r.fits(meta, nil); err != nil {
		return err
	}
	// The abuse guard's verdict on what is about to go live, settled in
	// meta.json before a single staged file moves in: a held replacement is
	// committed, as evidence, into a site nobody is served.
	var held error
	if len(r.pending) > 0 {
		ev, err := r.s.settleLocked(&o, r.site, r.pending, FindingUpload, "", false)
		if err != nil && !errors.Is(err, ErrHeld) {
			return err
		}
		held = err
		r.s.emit(ev)
	}

	moved := filepath.Join(r.site.dir, replaceCommitPrefix+randomSuffix())
	err = o.change(func() error {
		if err := commitRename(r.dir, moved); err != nil {
			return fmt.Errorf("commit replacement: %w", err)
		}
		r.moved = true
		// Until the live content is touched, the moved staging directory
		// goes when Commit does. Once clearing has begun it is the only copy
		// of the part of the upload not yet in place, so a failure from
		// there on keeps it — until the next replace of the site, which
		// removes it.
		keep := false
		defer func() {
			if !keep {
				os.RemoveAll(moved)
			}
		}()
		entries, err := os.ReadDir(moved)
		if err != nil {
			return fmt.Errorf("commit replacement: %w", err)
		}

		dst := r.site.ContentDir()
		// First, so that no end of this commit leaves the dumps of the files
		// before beside the new ones, or the new ones without a word.
		names, err := r.s.expectDatabases(r.site, r.dumps)
		if err != nil {
			return err
		}
		// Every refusal lies behind. The next step ends what the site was, so
		// the site says first what is to become of it.
		if r.end != nil {
			if err := r.noteEnding(&o, "b"); err != nil {
				return fmt.Errorf("commit replacement: %w", err)
			}
		}
		keep, r.cleared = true, true
		if err := clearContentDir(root, dst); err != nil {
			return fmt.Errorf("commit replacement: %w (the upload is kept in %s)", err, moved)
		}
		staged, err := os.OpenRoot(moved)
		if err != nil {
			return fmt.Errorf("commit replacement: %w (the upload is kept in %s)", err, moved)
		}
		defer staged.Close()
		for _, e := range entries {
			if err := fsx.ChangeIn(root, e.Name(), func() error {
				return fsx.Into(staged, e.Name(), root, e.Name(), func() error {
					return commitRename(filepath.Join(moved, e.Name()), filepath.Join(dst, e.Name()))
				})
			}); err != nil {
				return fmt.Errorf("commit replacement: %w (the rest of the upload is kept in %s)", err, moved)
			}
		}
		keep, r.placed = false, true
		// The files are in place, so what follows is done whatever becomes of
		// the other.
		var noted error
		if r.end == nil {
			// Whatever a take-over left behind, the site has files of its own.
			noted = r.noteEnding(&o, "")
		}
		return errors.Join(noted, r.s.takeDumps(r.site, r.dumps, names))
	})
	if err != nil && !r.placed {
		return err
	}
	// The site has its new files, whatever failed after them.
	r.s.acct.note(r.site, r.used+r.gitBytes, true)
	if held != nil {
		if err != nil {
			return errors.Join(held, err)
		}
		return held
	}
	if renewed := r.s.renewExpiryLocked(&o, r.site); err != nil || renewed != nil || r.end == nil {
		return errors.Join(err, renewed)
	}
	return r.end(&o)
}

// fits is asked right before a commit changes the site. Where the file system
// limits the site's files, a staged one counts as it moves in, and one the
// project holds open counts on after it was deleted. A commit that stopped for
// that halfway would leave neither the old site nor the new one.
//
// A replacement (live is nil) clears the content first, so without a running
// project it has the room its caps promise. An atomic upload into live gets the
// room of each file it overwrites only after the new one is in.
func (r *Replacement) fits(meta Meta, live *os.Root) error {
	runs := meta.Container != nil && meta.Container.Enabled
	if live == nil && !runs {
		return nil
	}
	room, entries, limited := fsx.Room(r.site.FilesDir(), r.site.dir)
	if !limited {
		return nil
	}
	const block = 4 << 10 // a file takes whole blocks
	if live == nil {
		if r.used+int64(r.count)*block > room || int64(r.count) > entries {
			return ErrNoRoom
		}
		return nil
	}
	for _, rel := range r.order {
		p := filepath.FromSlash(rel)
		fi, err := os.Lstat(filepath.Join(r.dir, p)) // Sitebin's own folder, no project's
		if err != nil {
			return err
		}
		if room -= fi.Size() + block; room < 0 {
			return ErrNoRoom
		}
		if old, err := live.Lstat(p); err != nil {
			if entries--; entries < 0 {
				return ErrNoRoom
			}
		} else if !runs {
			room += old.Size()
		}
	}
	return nil
}

// mergeMoved, when set, is told each path a merge commit moved into place,
// in order (a test's window on the order).
var mergeMoved func(rel string)

// noteEnding writes into the site's running test that the files of its version
// key are replacing the site's own, or with "" that none are any more
// (Test.Ending), as a change of o. The caller holds the site lock.
func (r *Replacement) noteEnding(o *op, key string) error {
	meta, err := readMeta(r.site.dir)
	if err != nil || !meta.Test.Running() || meta.Test.Ending == key {
		return err
	}
	test := *meta.Test
	test.Ending, meta.Test = key, &test
	if err := o.change(func() error { return writeMeta(r.site.dir, meta) }); err != nil {
		return err
	}
	r.site.Meta = meta
	return nil
}

// commitMerge is Commit for an atomic upload, under the site lock, with
// meta.json read: nothing is moved unless everything can be.
//
//  1. Every staged path is looked up in the live content, through the
//     content's os.Root: a folder or a link where a file goes, a path
//     through something that is not a folder, or one that leaves the content
//     (a link a container planted could lead to the site's meta.json)
//     refuses the whole upload, and so does a folder that cannot be changed,
//     or an entry of it that cannot be replaced (ErrReadOnly).
//  2. The caps are checked against the site as it is now: the bytes of the
//     files the upload overwrites leave, the staged bytes arrive, and only
//     new paths count as files.
//  3. The abuse guard's verdict is settled in meta.json (a held upload is
//     committed as evidence, as a replace is).
//  4. The staging directory moves into the site folder as one unit, then
//     each file is renamed into place in the order it came, by fsx.Rename:
//     out of that directory into the content, each path held to its own
//     root. Should a rename fail, the rest stays in the site's
//     .replace-commit-* directory (the next staged upload removes it), as a
//     replace's does.
func (r *Replacement) commitMerge(o *op) error {
	dst := r.site.ContentDir()
	if err := o.changeIf(func() (bool, error) {
		made := false
		for _, d := range []string{r.site.FilesDir(), dst} {
			if err := os.Mkdir(d, 0o755); err == nil {
				made = true
			} else if !errors.Is(err, fs.ErrExist) {
				return made, err
			}
		}
		return made, nil
	}); err != nil {
		return err
	}
	root, err := r.s.openContent(r.site)
	if err != nil {
		return err
	}
	defer root.Close()

	u, err := r.s.SiteUsage(r.site)
	if err != nil {
		return err
	}
	var leaving int64
	adding := 0
	checked := map[string]bool{} // folders in which everything can be changed
	for _, rel := range r.order {
		if d := path.Dir(rel); !checked[d] {
			all, err := fsx.CheckChange(root, rel)
			if errors.Is(err, fs.ErrPermission) {
				return readOnly(err)
			}
			if err != nil { // no folder, or a link out of the site or to nothing
				return fmt.Errorf("%w: %s", ErrBadPath, rel)
			}
			checked[d] = all
		}
		fi, err := root.Lstat(filepath.FromSlash(rel))
		switch {
		case err == nil && fi.Mode().IsRegular():
			leaving += fi.Size()
		case err == nil && fsx.Special(fi.Mode()):
			adding++ // no file of the site; the rename replaces it
		case err == nil:
			return fmt.Errorf("%w: %s is a folder or a link on the site", ErrBadPath, rel)
		case errors.Is(err, fs.ErrNotExist):
			adding++
		default:
			return fmt.Errorf("%w: %s", ErrBadPath, rel)
		}
	}
	// ByteCap now, not when the upload began: the owner's other sites may
	// have grown since, and the account cap counts them all.
	after := u.Bytes() - leaving + r.used
	if maxBytes, account := r.s.ByteCap(r.site); after > maxBytes {
		return refusal(ErrTooLarge, account)
	}
	if u.Files+adding > r.s.EffMaxFiles(r.site) {
		return ErrTooManyFiles
	}
	if err := r.fits(r.site.Meta, root); err != nil {
		return err
	}

	var held error
	if len(r.pending) > 0 {
		ev, err := r.s.settleLocked(o, r.site, r.pending, FindingUpload, "", false)
		if err != nil && !errors.Is(err, ErrHeld) {
			return err
		}
		held = err
		r.s.emit(ev)
	}

	moved := replaceCommitPrefix + randomSuffix()
	err = o.change(func() error {
		if err := commitRename(r.dir, filepath.Join(r.site.dir, moved)); err != nil {
			return fmt.Errorf("commit upload: %w", err)
		}
		r.moved = true
		keep := false
		defer func() {
			if !keep {
				os.RemoveAll(filepath.Join(r.site.dir, moved))
			}
		}()
		staged, err := os.OpenRoot(filepath.Join(r.site.dir, moved))
		if err != nil {
			return fmt.Errorf("commit upload: %w", err)
		}
		defer staged.Close()
		keep = true
		for _, rel := range r.order {
			p := filepath.FromSlash(rel)
			// Not changeIn: refused here, after the check above, the upload
			// is half in place, and that is an internal error.
			if err := fsx.ChangeIn(root, rel, func() error {
				if d := filepath.Dir(p); d != "." {
					if err := root.MkdirAll(d, 0o755); err != nil {
						return err
					}
				}
				return fsx.Rename(staged, p, root, p)
			}); err != nil {
				return fmt.Errorf("commit upload: %w (the rest of the upload is kept in %s)", err, moved)
			}
			if mergeMoved != nil {
				mergeMoved(rel)
			}
		}
		keep = false
		return nil
	})
	if err != nil {
		return err
	}
	r.s.acct.note(r.site, after, true)
	if held != nil {
		return held
	}
	return r.s.renewExpiryLocked(o, r.site)
}

// randomSuffix names a commit's directory inside the site folder.
func randomSuffix() string {
	var b [8]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// Abort discards the staged files and lets the next replacement of the site
// begin. It is harmless after Commit or a previous Abort, so callers defer it.
func (r *Replacement) Abort() {
	if r.finished {
		return
	}
	r.finished = true
	r.root.Close()
	os.RemoveAll(r.dir)
	if r.dumps != "" {
		os.RemoveAll(r.dumps)
	}
	r.s.staging.Delete(filepath.Base(r.dir))
	r.s.releaseReplace(r.site.ViewID)
}
