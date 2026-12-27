package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// A volume as a whole: a root folder of a container site's files, put in
// place, reserved or taken away. That is for a cluster, whose nodes each have
// a copy of a project's database of their own, beside the site's files: a new
// writer puts its copy in the place of what the replication left there.
//
// Each move is one rename inside the data directory, so a crash leaves every
// folder whole and in one of two places. Both parent folders are flushed
// after it, the new one first, and only then the next step runs or the caller
// hears of it: no later rename can be on the disk without an earlier one.
//
// A project that finds nothing at its database's place starts with an empty
// database, and an older version does so whatever this node has noted. So an
// empty file reserves the place, and what goes or comes there changes places
// with one, which is a single rename too.

// databaseFile is in every data folder of a MySQL server. A folder without it
// is not moved for a database.
const databaseFile = "mysql.ibd"

// ErrNotContainerSite: the site runs no containers, or none any more, so its
// folders are ordinary files.
var ErrNotContainerSite = errors.New("the site is not in container mode")

// afterVolumeStep, when set (tests only), runs after each single step on the
// disk that worked. An error of it is the step's.
var afterVolumeStep func(what string) error

// volumesSwap is false (tests only) for a file system on which two entries
// cannot change places in one step.
var volumesSwap = true

// ReplaceVolume puts the folder from in the place of the site's root folder
// name. What stands there is renamed to keep; only an empty folder, or the
// empty file of ReserveVolume, is removed. from and keep are slash paths
// below the data directory, both directly in
// cluster/node/replicas/<view id>/<name>.
//
// Whatever error it answers, or crash it ends in: while anything is at from,
// even an empty file, it is not done, and the next call does all that is left.
// A from that is missing is fs.ErrNotExist, and no other error is. Nothing
// moves then, but what an earlier call moved is flushed. As a rule that one put
// the folder in place; the caller looks whether a database is there, since
// somebody may have removed it.
//
// Once its checks have passed, a place that is free, or an empty folder, is
// reserved first; a refusal before that leaves it as it is. From then on it is
// never free: each step puts one thing there for another. Where the file
// system cannot do that (NFS, CIFS, ZFS before 2.2, all but Linux), it is free
// for the moment between two steps. An error in that moment reserves it again;
// only an end of the process just there leaves it free.
//
// The folder is this node's copy of a database, so neither a lock nor an
// expiry nor a project that is switched off is in its way.
func (s *Store) ReplaceVolume(site *Site, name, from, keep string) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	return o.change(func() error { return replaceVolume(s.root, site.ViewID, name, from, keep) })
}

// CheckVolumeCopy is the function of that name on a node that serves: it waits
// until nobody else works on the site's files.
func (s *Store) CheckVolumeCopy(site *Site, name, from string) error {
	l := s.lockSiteQuiet(site.ViewID)
	l.Lock()
	defer l.Unlock()
	return CheckVolumeCopy(s.root, site.ViewID, name, from)
}

// CheckVolumeCopy says whether ReplaceVolume would put the folder from in the
// place of the root folder name of the site viewID: nil, or the reason why not,
// which is the error of ReplaceVolume. That includes what stands there now and
// has to be moved away, but not the name it is kept under. from must be there:
// it is fs.ErrNotExist also while only the empty file of a call that was cut
// short is left.
//
// It changes nothing; a folder closed to its owner is opened for the look. It
// is for whoever notes the move before it is made, since a note of one that is
// always refused would hold the site for good. ReplaceVolume can fail all the
// same: something changed, the disk fails, or a folder is a mount point of the
// same file system. Another user's folder that nobody else can read is refused
// here even when it is empty, which ReplaceVolume finds out by removing it.
func CheckVolumeCopy(dataDir, viewID, name, from string) (err error) {
	if err := checkVolume(viewID, name, from); err != nil {
		return err
	}
	if _, err := containerMeta(dataDir, viewID); err != nil {
		return err
	}
	v, err := newVolume(dataDir, viewID, name)
	if err != nil {
		return err
	}
	defer v.close(&err)
	if _, err := v.folder(v.copies); err != nil {
		return err
	}
	if v.checkEmpty(from) == nil {
		return &fs.PathError{Op: "rename", Path: from, Err: fs.ErrNotExist}
	}
	if err := v.checkCopy(from); err != nil {
		return err
	}
	if err := v.openVolumeFiles(false); errors.Is(err, fs.ErrNotExist) {
		return nil // ReplaceVolume makes it
	} else if err != nil {
		return err
	}
	fi, err := v.root.Lstat(v.at)
	if errors.Is(err, fs.ErrNotExist) || err == nil && reserved(fi) {
		return nil
	}
	if err != nil {
		return err
	}
	err = v.movable(v.at, from) // where it is kept is beside from
	if errors.Is(err, fs.ErrPermission) && v.emptyFolder(v.at) {
		return nil // it is removed, not moved
	}
	return err
}

// ReserveVolume puts an empty file where the site's root folder name is
// missing or empty. PrepareVolume refuses what is no folder, in every version,
// so no project makes a new database there. Whatever else stands there stays.
//
// It marks nothing: the other nodes are not to fetch the file, and whoever
// reserves a volume holds the site back from them until it is replaced.
func (s *Store) ReserveVolume(site *Site, name string) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := s.lockSiteQuiet(site.ViewID)
	l.Lock()
	defer l.Unlock()
	return o.change(func() error {
		_, err := reserveVolume(s.root, site.ViewID, name)
		return err
	})
}

// ReserveVolumeAt is ReserveVolume for the folder of a node that leaves its
// cluster, and answers whether the empty file stands there now.
func ReserveVolumeAt(dataDir, viewID, name string) (held bool, err error) {
	return reserveVolume(dataDir, viewID, name)
}

// TakeVolume is TakeVolumeAt on a node that serves. It changes the site's
// files, so the other nodes drop the folder too unless the caller holds the
// site, or the folder, back from them.
func (s *Store) TakeVolume(site *Site, name, to string) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	return o.change(func() error { return TakeVolumeAt(s.root, site.ViewID, name, to) })
}

// TakeVolumeAt moves the root folder name of the site viewID, with a database
// in it, to the path to, which must not exist; see ReplaceVolume for what to
// can be. A folder that is missing is fs.ErrNotExist. A locked site is held as
// evidence, its databases included: ErrLocked.
//
// It is for a data directory no server works on yet.
func TakeVolumeAt(dataDir, viewID, name, to string) error {
	return takeVolumeAt(dataDir, viewID, name, to, true)
}

// CheckTakeVolumeAt says whether TakeVolumeAt with the same arguments would
// move the folder: nil, or the error it would answer. It changes nothing; a
// folder closed to its owner is opened for the look.
//
// It is for whoever notes the move before it is made. The folder to goes into
// may still be missing then: it is made with the note, on a cluster's node.
// TakeVolumeAt can fail all the same, as ReplaceVolume can after
// CheckVolumeCopy.
func CheckTakeVolumeAt(dataDir, viewID, name, to string) error {
	return takeVolumeAt(dataDir, viewID, name, to, false)
}

// takeVolumeAt is TakeVolumeAt, or without move only its checks.
func takeVolumeAt(dataDir, viewID, name, to string, move bool) (err error) {
	if err := checkVolume(viewID, name, to); err != nil {
		return err
	}
	meta, err := containerMeta(dataDir, viewID)
	if err != nil {
		return err
	}
	if meta.Locked != nil {
		return ErrLocked
	}
	v, err := newVolume(dataDir, viewID, name)
	if err != nil {
		return err
	}
	defer v.close(&err)
	if err := v.openVolumeFiles(false); err != nil {
		return err
	}
	_, err = v.folder(v.copies)
	if !move && errors.Is(err, fs.ErrNotExist) {
		_, err = v.folder(path.Dir(ClusterReplicasDir))
	}
	if err != nil {
		return err
	}
	if err := v.free(to); err != nil {
		return err
	}
	if _, err := v.folder(v.at); err != nil {
		return err
	}
	if err := v.movable(v.at, to); err != nil {
		return err
	}
	if err := v.checkDatabase(v.at); err != nil || !move {
		return err
	}
	if err := v.moveVolume(v.at, to); err != nil {
		return err
	}
	v.countNoMore(to)
	return v.sync(v.copies, v.files)
}

// ReleaseVolumeAt removes the empty file of ReserveVolume from the site
// viewID. Anything else stays, and it is no error when nothing is there. It
// asks nothing of the site, whose settings may be the reason why somebody
// releases the folder by hand.
func ReleaseVolumeAt(dataDir, viewID, name string) (err error) {
	if err := checkVolume(viewID, name); err != nil {
		return err
	}
	v, err := newVolume(dataDir, viewID, name)
	if err != nil {
		return err
	}
	defer v.close(&err)
	if err := v.openVolumeFiles(false); errors.Is(err, fs.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	fi, err := v.root.Lstat(v.at)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		// Perhaps an earlier call removed it and ended before the flush.
	case err != nil:
		return err
	case !reserved(fi):
		return nil
	default:
		if err := step("remove "+v.at, v.root.Remove(v.at)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return v.sync(v.files)
}

func replaceVolume(dataDir, viewID, name, from, keep string) (err error) {
	if err := checkVolume(viewID, name, from, keep); err != nil {
		return err
	}
	if from == keep {
		return fmt.Errorf("%w: %s cannot be kept where it is", ErrBadPath, from)
	}
	if _, err := containerMeta(dataDir, viewID); err != nil {
		return err
	}
	v, err := newVolume(dataDir, viewID, name)
	if err != nil {
		return err
	}
	defer v.close(&err)
	if _, err := v.folder(v.copies); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	fi, err := v.root.Lstat(from)
	if left := err == nil && reserved(fi); left || errors.Is(err, fs.ErrNotExist) {
		return v.settleVolume(from, left)
	}
	if err := v.checkCopy(from); err != nil {
		return err
	}
	if err := v.openVolumeFiles(true); err != nil {
		return err
	}
	// An earlier call may have ended between a rename and its flush. This also
	// shows that both folders can be flushed, before anything moves.
	if err := v.sync(v.files, v.copies); err != nil {
		return err
	}
	held, err := v.reserve()
	if err == nil && !held {
		err = v.setAside(keep)
	}
	if err == nil {
		err = v.putInPlace(from)
	}
	if err != nil && v.free(v.at) == nil { // whoever freed it
		err = errors.Join(err, v.makeEmpty(v.at), v.sync(v.files))
	}
	if errors.Is(err, fs.ErrNotExist) {
		// Only a source that is missing from the start may say so.
		err = fmt.Errorf("%s or %s was changed in the meantime: %v", v.at, from, err)
	}
	return err
}

// settleVolume ends a ReplaceVolume whose source is gone. An earlier call may
// have ended before it flushed its last step, or, with left, before it removed
// the empty file that came to from for the folder.
func (v *volume) settleVolume(from string, left bool) error {
	if err := v.openVolumeFiles(false); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := v.sync(v.files, v.copies); err != nil {
		return err
	}
	if left {
		if err := v.removeEmpty(from); err != nil {
			return err
		}
		if err := v.sync(v.copies); err != nil {
			return err
		}
		if _, err := v.folder(v.at); err == nil && v.checkDatabase(v.at) == nil {
			return nil
		}
	}
	return &fs.PathError{Op: "rename", Path: from, Err: fs.ErrNotExist}
}

// setAside moves what stands at the volume's place to keep, with the empty
// file in its place.
func (v *volume) setAside(keep string) error {
	if err := v.movable(v.at, keep); err != nil {
		return err
	}
	// It may be there, from a call that ended before the swap.
	if v.checkEmpty(keep) != nil {
		if err := v.makeEmpty(keep); err != nil {
			return err
		}
	}
	if err := v.sync(v.copies); err != nil {
		return err
	}
	err := v.swapVolume(v.at, keep)
	if err == nil {
		v.countNoMore(keep)
		return v.sync(v.copies, v.files)
	}
	if v.checkEmpty(keep) == nil {
		if rerr := v.removeEmpty(keep); rerr != nil {
			return errors.Join(err, rerr)
		}
	}
	if !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	// The flush comes after both: the place is free no longer than it has to be.
	if err := v.moveVolume(v.at, keep); err != nil {
		return err
	}
	if err := v.makeEmpty(v.at); err != nil {
		return err
	}
	v.countNoMore(keep)
	return v.sync(v.copies, v.files)
}

// countNoMore takes what was moved to p out of the storage limit the file
// system may keep for the site's files, where there may be no room for two
// databases. It is moved all the same when that fails.
func (v *volume) countNoMore(p string) {
	if err := fsx.Out(v.root, p); err != nil {
		slog.Warn("store: a database's folder that was moved away still counts in its site's limit", "folder", p, "err", err)
	}
}

// putInPlace puts the folder from in the place of the empty file.
func (v *volume) putInPlace(from string) error {
	if err := v.checkEmpty(v.at); err != nil {
		return err
	}
	err := v.swapVolume(from, v.at)
	if err == nil {
		if err := v.sync(v.files, v.copies); err != nil {
			return err
		}
		if err := v.removeEmpty(from); err != nil {
			return err
		}
		return v.sync(v.copies)
	}
	if !errors.Is(err, errors.ErrUnsupported) {
		return err
	}
	if err := v.removeEmpty(v.at); err != nil { // as short as in setAside
		return err
	}
	if err := v.moveVolume(from, v.at); err != nil {
		return err
	}
	return v.sync(v.files, v.copies)
}

func reserveVolume(dataDir, viewID, name string) (held bool, err error) {
	if err := checkVolume(viewID, name); err != nil {
		return false, err
	}
	if _, err := containerMeta(dataDir, viewID); err != nil {
		return false, err
	}
	v, err := newVolume(dataDir, viewID, name)
	if err != nil {
		return false, err
	}
	defer v.close(&err)
	if err := v.openVolumeFiles(true); err != nil {
		return false, err
	}
	return v.reserve()
}

// checkVolume checks the names an operation is given: the site's, its
// folder's, and the paths of copies of that folder.
func checkVolume(viewID, name string, copies ...string) error {
	if !ids.ValidID(viewID) {
		return fmt.Errorf("%w: %q is not a site", ErrBadPath, viewID)
	}
	if !ValidVolumeFolder(name) {
		return fmt.Errorf("%w: %q is not a folder name", ErrBadPath, name)
	}
	for _, p := range copies {
		dir := path.Join(ClusterReplicasDir, viewID, name)
		if name, ok := strings.CutPrefix(p, dir+"/"); !ok || !ValidVolumeFolder(name) {
			return fmt.Errorf("%w: %q is not in %s", ErrBadPath, p, dir)
		}
	}
	return nil
}

// containerMeta is the settings of a site in container mode as they are now.
func containerMeta(dataDir, viewID string) (Meta, error) {
	meta, err := readMeta(filepath.Join(dataDir, sitesDirName, viewID))
	if errors.Is(err, fs.ErrNotExist) {
		return Meta{}, ErrNotFound
	}
	if err == nil && meta.Mode != ModeContainer {
		err = ErrNotContainerSite
	}
	return meta, err
}

// reserved reports whether fi is ReserveVolume's empty file.
func reserved(fi fs.FileInfo) bool { return fi.Mode().IsRegular() && fi.Size() == 0 }

// step is err, or what a test makes of a step that worked.
func step(what string, err error) error {
	if err == nil && afterVolumeStep != nil {
		return afterVolumeStep(what)
	}
	return err
}

// volume is where a site's root folder is, and this node's copies of it. All
// paths are slash paths below root, the data directory: a rename takes two
// folders of one root.
type volume struct {
	root   *os.Root
	at     string                    // sites/<id>/files/<name>
	files  string                    // sites/<id>/files
	copies string                    // cluster/node/replicas/<id>/<name>
	lock   func(root *os.Root) error // closes files again; nil: it was open
}

func newVolume(dataDir, viewID, name string) (*volume, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	files := path.Join(sitesDirName, viewID, "files")
	return &volume{root: root, at: files + "/" + name, files: files, copies: path.Join(ClusterReplicasDir, viewID, name)}, nil
}

// close ends an operation that answers *err.
func (v *volume) close(err *error) {
	if v.lock != nil {
		if lerr := v.lock(v.root); lerr != nil {
			*err = errors.Join(*err, lerr)
		}
	}
	v.root.Close()
}

// openVolumeFiles reaches the site's folder of files, which it makes if it is
// missing and may be made. One that is closed to its owner is open until
// close.
func (v *volume) openVolumeFiles(create bool) error {
	fi, err := v.folder(v.files)
	if create && errors.Is(err, fs.ErrNotExist) {
		if err := step("make "+v.files, v.root.Mkdir(v.files, 0o755)); err != nil {
			return err
		}
		if err := v.sync(path.Dir(v.files)); err != nil {
			return err
		}
		fi, err = v.folder(v.files)
	}
	if err != nil {
		return err
	}
	v.lock = fsx.UnlockEntry(v.root, v.files, fi)
	return nil
}

// folder is the folder at p. Everything on the way must be a folder too: a
// link would lead a rename elsewhere.
func (v *volume) folder(p string) (fi fs.FileInfo, err error) {
	parts := strings.Split(p, "/")
	for i := range parts {
		dir := strings.Join(parts[:i+1], "/")
		if fi, err = v.root.Lstat(dir); err != nil {
			return nil, err
		}
		if !fi.IsDir() {
			return nil, fmt.Errorf("%w: %s is not a folder", ErrBadPath, dir)
		}
	}
	return fi, nil
}

// checkCopy refuses a source of ReplaceVolume.
func (v *volume) checkCopy(from string) error {
	if _, err := v.folder(from); err != nil {
		return err
	}
	if err := v.movable(from, v.at); err != nil {
		return err
	}
	return v.checkDatabase(from)
}

// checkDatabase refuses a folder at p without a database in it.
func (v *volume) checkDatabase(p string) (err error) {
	fi, err := v.root.Lstat(p)
	if err != nil {
		return err
	}
	if lock := fsx.UnlockEntry(v.root, p, fi); lock != nil {
		defer func() {
			if lerr := lock(v.root); lerr != nil {
				err = errors.Join(err, lerr)
			}
		}()
	}
	fi, err = v.root.Lstat(p + "/" + databaseFile)
	if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.Mode().IsRegular() {
		return fmt.Errorf("%w: %s holds no database", ErrBadPath, p)
	}
	return err
}

// emptyFolder reports whether a look into the folder at p shows that it is
// empty.
func (v *volume) emptyFolder(p string) bool {
	if _, err := v.folder(p); err != nil {
		return false
	}
	f, err := v.root.Open(p)
	if err != nil {
		return false
	}
	defer f.Close()
	_, err = f.ReadDir(1)
	return err == io.EOF
}

// free refuses a place that is taken. A rename of a file or a link would
// replace a file there.
func (v *volume) free(p string) error {
	_, err := v.root.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err == nil {
		err = &fs.PathError{Op: "rename", Path: p, Err: fs.ErrExist}
	}
	return err
}

// movable says before a move whether it will be refused. A folder changes
// when it gets another parent folder, so one that belongs to another user can
// only be moved if that user lets others write to it.
func (v *volume) movable(from, to string) error {
	err := fsx.CheckRename(v.root, from, to)
	if errors.Is(err, syscall.EXDEV) {
		return fmt.Errorf("%s cannot be moved to %s: they must be on one file system, with neither of them mounted there: %w", from, to, syscall.EXDEV)
	}
	var refused *fs.PathError
	if errors.Is(err, fs.ErrPermission) && errors.As(err, &refused) {
		return fmt.Errorf("%s belongs to another user, who does not let Sitebin move it or what is in it: %w", refused.Path, fs.ErrPermission)
	}
	return err
}

// reserve puts the empty file at the volume's place when nothing stands there,
// or an empty folder, and answers whether it stands there now. Anything else
// stays. What it answers is on the disk.
func (v *volume) reserve() (held bool, err error) {
	fi, err := v.root.Lstat(v.at)
	free := errors.Is(err, fs.ErrNotExist)
	if err != nil && !free {
		return false, err
	}
	if !free && fi.IsDir() {
		// The removal itself says whether a folder is empty, also of one that
		// cannot be read.
		err := step("remove "+v.at, v.root.Remove(v.at))
		if err != nil && !errors.Is(err, fs.ErrExist) {
			return false, err
		}
		free = err == nil
	}
	if free {
		if err := v.makeEmpty(v.at); err != nil {
			return false, err
		}
	}
	return free || reserved(fi), v.sync(v.files)
}

// makeEmpty makes the empty file at p; what is there already is fs.ErrExist.
func (v *volume) makeEmpty(p string) error {
	if err := v.free(p); err != nil { // Windows says something else of a folder
		return err
	}
	f, err := v.root.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err == nil {
		err = errors.Join(f.Sync(), f.Close())
	}
	return step("create "+p, err)
}

// checkEmpty refuses anything at p but the empty file: an FTP client asks for
// no lock before it puts something there.
func (v *volume) checkEmpty(p string) error {
	fi, err := v.root.Lstat(p)
	if err == nil && !reserved(fi) {
		err = &fs.PathError{Op: "replace", Path: p, Err: fs.ErrExist}
	}
	return err
}

// removeEmpty removes the empty file at p, and nothing else.
func (v *volume) removeEmpty(p string) error {
	err := v.checkEmpty(p)
	if err == nil {
		err = v.root.Remove(p)
	}
	return step("remove "+p, err)
}

func (v *volume) moveVolume(from, to string) error {
	return step("rename "+from+" to "+to, fsx.RenameUnlocked(v.root, from, to))
}

// swapVolume makes the entries at from and to change places in one step, or
// answers errors.ErrUnsupported.
func (v *volume) swapVolume(from, to string) error {
	err := errors.ErrUnsupported
	if volumesSwap {
		err = fsx.SwapUnlocked(v.root, from, to)
	}
	return step("swap "+from+" and "+to, err)
}

// sync flushes these folders, in this order.
func (v *volume) sync(dirs ...string) error {
	for _, d := range dirs {
		if err := step("sync "+d, syncDir(v.root, d)); err != nil {
			return err
		}
	}
	return nil
}
