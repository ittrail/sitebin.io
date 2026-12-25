package httpapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A test that ends with version B: the other site's files replace the site's
// own, and the settings that belong to files come with them. Everything else
// is the site's and stays: its addresses, forms, statistics, name, admins,
// password and repository. The other site is only read.
//
//  1. The site's one replace is claimed, and the snapshots agent, where there
//     is one, takes a snapshot of the files that are about to go.
//  2. The other site's files are staged, scanned and counted like an upload.
//     Then nobody may write to that site for a moment, in which the copy is
//     compared with it and its settings are read.
//  3. The files are swapped in, and the settings and the end of the test are
//     written, under one hold of the site's lock.
//
// Until 3 a failure changes nothing. If 3 breaks off the test runs on, and says
// that it is ending with version B (store.Test.Ending): ending it with version B
// again goes through all of it once more and finishes it, this time also when no
// snapshot can be taken. Version A cannot be kept any more, until the site gets
// files of its own again. During 3, and until then, everybody is served version
// B from its own site, whole (servedVersion), unless the test is paused, as by a
// view password on that site: then it is what is on this one. When the other
// site is gone by then, the test ends with the files that are there (endAsItIs).

const (
	// takeOverTime bounds a take-over, which goes on when its request ends.
	takeOverTime = 45 * time.Minute
	// lateSnapshotTime bounds the snapshot of one that can do without: an agent
	// that hangs must leave time for the copy.
	lateSnapshotTime = 10 * time.Minute

	changedNothing = " This take-over changed nothing, and the test goes on."
	// stillUnfinished is changedNothing while an earlier one is half done.
	stillUnfinished = " This take-over changed nothing, and the one before it is still unfinished. If version B cannot be used any more," + replaceAll + "."
	stopUploads     = " If something uploads to it by itself, stop it first."
	// replaceAll is what gives a site files of its own again (Test.Ending).
	replaceAll = " replace all files of this site or restore a version of it"

	filesTakenOver = "Version B's files are on this site now"
	takeOverAgain  = " End it with version B again to finish."
	// mixMeanwhile is what an unfinished take-over means while the test is paused.
	mixMeanwhile = " Nothing is counted meanwhile. Whoever can open this site gets the files that are on it now, which can be a mix of both versions."
)

// takeOverStep is told how far a take-over is: "copied" before the copy is
// compared with the other site; then, under the site's lock, "checked" before
// the files are swapped and "committed" before the test is ended. It is a
// test's window and does nothing.
var takeOverStep = func(string) {}

// errVersionChanged is a take-over that found the other site changing.
var errVersionChanged = errors.New("the other site's files changed while they were copied")

// tryLater is a refusal that is over in a moment.
type tryLater struct{ text string }

func (e *tryLater) Error() string { return e.text }

// wouldPublish refuses a take-over that would make files public which are behind
// a view password on the other site, until the request says that this is known.
type wouldPublish struct{ text string }

func (e *wouldPublish) Error() string { return e.text }

var errWouldPublish = &wouldPublish{"The other site has a view password and this site has none, so its files would become public here. " +
	"To take them over all the same, end the test with make_public."}

// takeOverVersion ends the site's running test with the other version: b's
// files replace the site's own, and the test ends with the outcome "b". The
// caller has checked that whoever asks manages both sites as they were loaded,
// b as onOther. It is asked again under the site's lock, before the files are
// swapped and before the test ends. The notices are about what the site is now.
func (a *API) takeOverVersion(ctx context.Context, r *http.Request, site, b *store.Site, onOther actor, test store.Test, makePublic bool) ([]abNotice, error) {
	// The claim first: a site busy with another replace is told so before a
	// snapshot is taken for nothing.
	rep, err := a.st.BeginReplace(site)
	if err != nil {
		return nil, err
	}
	defer rep.Abort()
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), takeOverTime)
	defer cancel()
	act := a.actorOf(r)
	got, err := a.takeFiles(ctx, rep, site, b, test.ID, makePublic, a.stillTakesOver(site, act, b, onOther, test.ID))
	switch {
	case err == nil:
		noteOf(r).files = got.files
		a.log.Info("test: ended with version b", "id", site.ViewID, "files", got.files)
		var notices []abNotice
		if losesPassword(got.now, site.Meta) {
			notices = append(notices, abNotice{string(abPassword), "Version B has a view password and this site has none, so version B's files are public here now. " +
				"Set a view password on this site if they should not be."})
		}
		if got.noSnapshot {
			notices = append(notices, abNotice{abNoSnapshot, "No snapshot of this site could be taken before version B's files were copied again. " +
				"What was uploaded or changed here since the first try may be in no backup."})
		}
		return notices, nil
	case !rep.Cleared():
		return nil, a.notTakenOver(site, err)
	}
	// The answer is an error, which is not recorded, but the site has new
	// files.
	e := entryFor(r, act, provenance.ActionReplace)
	e.Files, e.Detail = got.files, provenance.DetailVersionB
	if !rep.Placed() {
		e.Detail = provenance.DetailVersionBPart
	}
	a.record(site, e)
	a.log.Error("test: version b was taken over in part", "id", site.ViewID, "placed", rep.Placed(), "err", err)
	return nil, a.notFinished(site.ViewID, rep.Placed(), err)
}

// losesPassword reports whether files that are behind from's view password are
// behind none on the site to: it is no setting of the files, so it does not come
// with them.
func losesPassword(from, to store.Meta) bool {
	return from.ViewPasswordProtected && !to.ViewPasswordProtected
}

// stillTakesOver answers the check a take-over makes of both sites, with the
// site's meta as it is at that moment: the test still runs, neither site is
// locked or has changed its type or its owner, b is not closed to visitors, and
// the caller, act on the site and onOther on b, manages both. Its refusals say
// what is wrong and not what came of it. It reads b anew each time and answers
// its settings, for what else depends on them.
func (a *API) stillTakesOver(site *store.Site, act actor, b *store.Site, onOther actor, testID string) func(store.Meta) (theirs store.Meta, err error) {
	was := site.Meta
	refuse := func(format string, args ...any) error { return &apiError{409, fmt.Sprintf(format, args...)} }
	stands := func(was, now store.Meta, act actor, which string) error {
		sameOwner, holds := standingNow(was, now, act)
		if !sameOwner {
			return refuse("%s has just changed hands.", which)
		}
		if !holds {
			return refuse("You no longer manage %s.", strings.ToLower(which[:1])+which[1:])
		}
		return nil
	}
	return func(m store.Meta) (theirs store.Meta, err error) {
		if m.IsLocked() {
			return theirs, store.ErrLocked
		}
		if err := stands(was, m, act, "This site"); err != nil {
			return theirs, err
		}
		if !m.Test.Running() || m.Test.ID != testID {
			return theirs, store.ErrTestChanged
		}
		if m.Mode != store.ModeWebserver {
			return theirs, refuse("%s", obstacle(string(abType), false).Text)
		}
		now, err := there(a.st.ByViewID(b.ViewID))
		if errors.Is(err, store.ErrNotFound) {
			return theirs, refuse("%s", obstacle(string(abMissing), true).Text)
		}
		if err != nil {
			return theirs, err
		}
		switch theirs = now.Meta; {
		case theirs.IsLocked():
			return theirs, refuse("%s", obstacle(string(abLocked), true).Text)
		case theirs.OwnerAccountID != m.OwnerAccountID:
			return theirs, refuse("%s", obstacle(string(abOwner), true).Text)
		case theirs.Mode != store.ModeWebserver:
			return theirs, refuse("%s", obstacle(string(abType), true).Text)
		case closedToVisitors(now): // nobody sees its files, and here everybody would
			return theirs, refuse("%s", obstacle(string(abClosed), true).Text)
		}
		return theirs, stands(b.Meta, theirs, onOther, "The other site")
	}
}

// brought is what a take-over brought: how many files, version b's settings as
// they were with these files, and whether it went on without a snapshot of what
// the site was before.
type brought struct {
	files      int
	theirs     store.Meta
	noSnapshot bool
	// now are version b's settings as they were when they were last asked
	// for: what does not belong to the files counts as it is then.
	now store.Meta
}

// takeFiles replaces the site's files with b's through rep and ends the test.
// What an error leaves behind is rep's to say.
func (a *API) takeFiles(ctx context.Context, rep *store.Replacement, site, b *store.Site, testID string, makePublic bool, still func(store.Meta) (store.Meta, error)) (got brought, err error) {
	noStartPage := &apiError{409, obstacle(string(abStart), true).Text}
	if got.now, err = still(site.Meta); err != nil {
		return got, err
	}
	// Said before anything is copied, and again of what the two sites are when
	// the files are swapped.
	if !makePublic && losesPassword(got.now, site.Meta) {
		return got, errWouldPublish
	}
	if ok, err := hasStartPage(b); err != nil {
		return got, err
	} else if !ok {
		return got, noStartPage
	}
	// The same for a site somebody is uploading to right now.
	if err := a.holdOther(b, func(store.Meta) error { return a.noneArriving(b) }); err != nil {
		return got, err
	}
	// A few bytes ask for a snapshot of the whole instance and a copy as large
	// as a site may be.
	if !a.backupRestores.Allow(site.ViewID) {
		return got, &apiError{429, "Too many attempts to replace this site's files in a short time. Try again in a few minutes."}
	}
	lost := &apiError{409, "This site's files were changed while version B's were copied, and that change would be lost. Look at it, then end the test again." + stopUploads}
	ownFiles := func() (versionFiles, error) {
		files, err := readVersion(ctx, site, nil, true)
		if errors.Is(err, errVersionChanged) {
			err = lost
		}
		return files, err
	}
	read := time.Now()
	own, err := ownFiles()
	if err != nil {
		return got, err
	}
	if a.snap != nil {
		// The snapshot before the first take-over has the site's own files. One
		// that only finishes it does not leave the site in halves for want of
		// another, and says so. Read now, when nobody else can replace the files
		// any more.
		fresh, err := a.st.ByViewID(site.ViewID)
		if err != nil {
			return got, err
		}
		finishes := fresh.Meta.Test.Running() && fresh.Meta.Test.Ending != ""
		if err := a.snapshotFirst(ctx, finishes); err != nil {
			a.log.Error("test: snapshot before a take-over", "id", site.ViewID, "goes_on", finishes, "err", err)
			if !finishes {
				return got, &apiError{503, "A snapshot of this site's files could not be taken first. Try again in a few minutes."}
			}
			got.noSnapshot = true
		}
		// It can take minutes: no copy of a site the caller has lost since.
		if fresh, err = a.st.ByViewID(site.ViewID); err != nil {
			return got, err
		}
		if got.now, err = still(fresh.Meta); err != nil {
			return got, err
		}
	}

	// Without b's lock, which would keep its owner and the operator out for as
	// long as the copy takes.
	copied, err := readVersion(ctx, b, rep.SaveFile, false)
	if err != nil {
		return got, err
	}
	takeOverStep("copied")
	// Half of an upload to b, or two halves of two, is no version anybody
	// meant. So b was whole at one moment, and the copy is what it was then.
	if err := a.holdOther(b, func(m store.Meta) error {
		if err := a.noneArriving(b); err != nil {
			return err
		}
		now, err := readVersion(ctx, b, nil, false)
		if err != nil {
			return err
		}
		if !maps.Equal(copied, now) {
			return errVersionChanged
		}
		if !copied.hasStartPage(m) {
			return noStartPage
		}
		got.theirs = m
		return nil
	}); err != nil {
		return got, err
	}

	rep.RefuseHeld()
	// It can run twice, a minute apart (store.Replacement.Commit): whatever
	// it asks for is read anew.
	rep.Guard(func(m store.Meta) error {
		var err error
		if got.now, err = still(m); err != nil {
			return err
		}
		if a.uploading.underWay(site.ViewID) { // the rest of it would arrive among version b's files
			return store.ErrTestBusy
		}
		now, err := ownFiles()
		if err != nil {
			return err
		}
		if !own.unchanged(now, read) {
			return lost
		}
		if !makePublic && losesPassword(got.now, m) {
			return errWouldPublish
		}
		takeOverStep("checked")
		return nil
	})
	got.files = len(copied)
	err = rep.CommitEndingTest(testID, func(m *store.Meta) error {
		takeOverStep("committed")
		var err error
		if got.now, err = still(*m); err != nil {
			return err
		}
		m.SPAFallback, m.NotFoundPage = got.theirs.SPAFallback, got.theirs.NotFoundPage
		m.Cache, m.CacheRules = got.theirs.Cache, slices.Clone(got.theirs.CacheRules)
		return nil
	})
	return got, err
}

// snapshotFirst has the agent take a snapshot, within less time when the
// take-over goes on without one.
func (a *API) snapshotFirst(ctx context.Context, optional bool) error {
	if optional {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, lateSnapshotTime)
		defer cancel()
	}
	_, err := a.snap.BackupNow(ctx)
	return err
}

var errOtherBusy = &tryLater{"The other site is being changed right now, for example by an upload. Try again when it is done."}

// holdOther is the store's HoldStill for the test's other site.
func (a *API) holdOther(b *store.Site, fn func(store.Meta) error) error {
	err := a.st.HoldStill(b, fn)
	switch {
	case errors.Is(err, store.ErrTestBusy):
		return errOtherBusy
	case errors.Is(err, store.ErrNotFound):
		return &apiError{409, obstacle(string(abMissing), true).Text}
	}
	return err
}

// noneArriving refuses the other site while files are on their way into it: the
// copy would be whole, and not what its owner means by version B. An FTP session
// can last for hours, so its file is named.
func (a *API) noneArriving(b *store.Site) error {
	if a.uploading.underWay(b.ViewID) {
		return errOtherBusy
	}
	rel, ok := a.st.Arriving(b.ViewID)
	if !ok {
		return nil
	}
	return namesFile("A file of the other site is still arriving%s. Wait until it is there, then try again."+stopUploads, rel)
}

// versionFiles are a site's files as they were read, by path.
type versionFiles map[string]fileState

type fileState struct{ size, modified int64 }

// closedFolder stands in versionFiles for a folder that cannot be read.
var closedFolder = fileState{size: -1}

// unchanged reports whether now, the same site's files as they were read later,
// are still c, which was read at the time read. A folder that could not be read
// then may be open by now (store.SetReclaimer): what is in it is no change,
// unless it was written since. A file's time can lag behind the clock, so what
// was written in the second before counts too.
func (c versionFiles) unchanged(now versionFiles, read time.Time) bool {
	since := read.Add(-time.Second).UnixNano()
	for rel, was := range c {
		if is, there := now[rel]; there && is != was || !there && was != closedFolder {
			return false
		}
	}
	for rel, is := range now {
		if _, known := c[rel]; !known && (!c.wasClosed(rel) || is.modified >= since) {
			return false
		}
	}
	return true
}

// wasClosed reports whether rel lies in a folder that could not be read.
func (c versionFiles) wasClosed(rel string) bool {
	for i := range rel {
		if rel[i] == '/' && c[rel[:i]] == closedFolder {
			return true
		}
	}
	return false
}

// hasStartPage is hasStartPage for the copy of a site with these settings.
func (c versionFiles) hasStartPage(m store.Meta) bool {
	names := indexNames
	if m.SPAFallback {
		names = names[:1]
	}
	return slices.ContainsFunc(names, func(name string) bool { _, ok := c[name]; return ok })
}

// readVersion hands every file of a site to save, which may be nil, and returns
// what they were. Only files are files: a link is not followed, wherever it
// leads, and nothing a container left behind can hold the reading up. The names
// Sitebin keeps for its markers are left out, whatever they are. A file or
// folder that cannot be read ends the copy, so it is never a part. A site that
// is to be replaced may have one: replacing all files is a way to get rid of it.
func readVersion(ctx context.Context, site *store.Site, save func(rel string, r io.Reader) error, replaced bool) (versionFiles, error) {
	out := versionFiles{}
	root, err := store.OpenServedRoot(site)
	if errors.Is(err, fs.ErrNotExist) {
		return out, nil // no folder, no files
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()
	var passBy func(string)
	if replaced {
		passBy = func(folder string) { out[folder] = closedFolder }
	}
	err = store.WalkFiles(root, func(rel string, fi fs.FileInfo, _ func() (string, error)) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if top, _, _ := strings.Cut(rel, "/"); strings.HasPrefix(strings.ToLower(top), ".sitebin-") {
			if fi.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if !fi.Mode().IsRegular() {
			return nil
		}
		if save == nil {
			out[rel] = stateOf(fi)
			return nil
		}
		state, err := copyFile(ctx, root, rel, save)
		out[rel] = state
		return err
	}, passBy)
	return out, err
}

func copyFile(ctx context.Context, root *os.Root, rel string, save func(string, io.Reader) error) (fileState, error) {
	f, fi, err := fsx.OpenRegular(root, rel)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, fsx.ErrNotRegular):
		return fileState{}, errVersionChanged // since the walk saw it
	case errors.Is(err, fs.ErrPermission):
		return fileState{}, namesFile("The other site has a file that cannot be read%s. Delete it first.", rel)
	case err != nil:
		return fileState{}, err
	}
	defer f.Close()
	err = save(rel, &ctxReader{ctx, f})
	switch {
	case errors.Is(err, store.ErrTooDeep): // before ErrBadPath, which it also is
		return fileState{}, namesFile(fmt.Sprintf("The other site has a file in more than %d folders%%s. Move or delete it first.", store.MaxFolderDepth), rel)
	case errors.Is(err, store.ErrBadPath):
		return fileState{}, namesFile("The other site has a file whose name no upload could have%s. Rename or delete it first.", rel)
	case err != nil:
		return fileState{}, err
	}
	return stateOf(fi), nil
}

func stateOf(fi fs.FileInfo) fileState { return fileState{fi.Size(), fi.ModTime().UnixNano()} }

// namesFile is a refusal because of the file or folder rel of the other site.
// Whoever may not read the site is told it without the name.
func namesFile(format, rel string) error {
	if len(rel) > 200 {
		rel = "…" + strings.ToValidUTF8(rel[len(rel)-200:], "")
	}
	return &briefedError{&apiError{409, fmt.Sprintf(format, fmt.Sprintf(": %q", rel))}, fmt.Sprintf(format, "")}
}

// ctxReader ends with its context.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *ctxReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

// notTakenOver is what the owner hears of a take-over that did not get to the
// site's files.
func (a *API) notTakenOver(site *store.Site, err error) error {
	nothing, already := changedNothing, ""
	if endingWithB(site) {
		nothing, already = stillUnfinished, " Whatever that one has copied is public here already."
	}
	say := func(code int, text string) error { return &apiError{code, text + nothing} }
	var refused *apiError
	var later *tryLater
	var public *wouldPublish
	var brief *briefedError
	switch {
	case errors.As(err, &brief):
		return &briefedError{&apiError{brief.code, brief.msg + nothing}, brief.brief + nothing}
	case errors.Is(err, store.ErrTestChanged), errors.Is(err, store.ErrTestBusy), errors.Is(err, store.ErrLocked),
		errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrFollower):
		return err // about this site, and said as for any other request
	case asAPIError(err, &refused):
		return say(refused.code, refused.msg)
	case errors.As(err, &later):
		return &tryLater{later.text + nothing}
	case errors.As(err, &public):
		return &wouldPublish{public.text + nothing + already}
	case errors.Is(err, errVersionChanged):
		return &tryLater{"The other site's files changed while they were copied. Try again when nobody uploads to it." + nothing}
	case errors.Is(err, store.ErrUnreadable):
		return &briefedError{&apiError{409, "On the other site " + unreadableMessage(err) + nothing},
			"A folder of the other site cannot be read." + nothing}
	case errors.Is(err, store.ErrReadOnly):
		return &briefedError{&apiError{403, "This site's files cannot be replaced: " + readOnlyMessage(err) + nothing},
			"This site's files cannot be replaced: a folder of it cannot be changed" + readOnlyHelp + nothing}
	case errors.Is(err, store.ErrWouldHold):
		return say(403, "Version B's files did not pass this server's check of uploads.")
	case errors.Is(err, store.ErrAccountFull): // before ErrTooLarge, which it also is
		return say(413, "Version B's files do not fit: your sites together would hold more than your plan allows. Delete files or sites, or upgrade.")
	case errors.Is(err, store.ErrTooLarge):
		return say(413, "Version B's files are larger than this site may be.")
	case errors.Is(err, store.ErrTooManyFiles):
		return say(413, "Version B has more files than this site may have.")
	}
	a.log.Error("test: version b's files could not be taken over", "id", site.ViewID, "err", err)
	return say(500, "Version B's files could not be taken over. Try again in a few minutes.")
}

// notFinished is what the owner hears of a take-over that broke off once the
// site's old files began to go: all says whether version B's are all there.
func (a *API) notFinished(viewID string, all bool, err error) error {
	var refused *apiError
	switch {
	case !all:
		return &apiError{500, "This site's files could not all be replaced, and they may be incomplete now. The test still runs." + a.servedMeanwhile(viewID) + takeOverAgain}
	case errors.Is(err, store.ErrLocked), errors.Is(err, store.ErrHeld):
		return &apiError{403, filesTakenOver + ", but the site was locked before the test could be ended."}
	case asAPIError(err, &refused):
		return &apiError{refused.code, filesTakenOver + ", but the test was not ended. " + refused.msg}
	}
	return &apiError{500, filesTakenOver + ", but the test could not be ended." + takeOverAgain}
}

// servedMeanwhile says what visitors get until the take-over that broke off on
// the site is finished.
func (a *API) servedMeanwhile(viewID string) string {
	site, err := a.st.ByViewID(viewID)
	if err != nil || !endingWithB(site) {
		return ""
	}
	if b, _ := a.testInEffect(site); b == nil {
		return mixMeanwhile
	}
	return " Until it is ended, every visitor gets version B, straight from its own site, and nobody is counted."
}
