package store

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/fsx"
)

// A restore brings a container site's databases back as dumps
// (<data>/db-restore/<view id>/), beside the files a backup copied while the
// server wrote them. Before the project starts again its runtime builds a new
// data folder from the dump, and the store puts it in the old one's place.
//
// The swap is two renames. Both go through an os.Root of the site's folder:
// the site's files are its container's to arrange, and a link there must not
// lead a rename into another site. What is set aside meanwhile lies in the
// site's folder too, with a note of where it belongs, so that an end between
// the two renames is put right by the next attempt.
//
// The dumps are on this node alone, while the site's settings go to every node
// of a cluster. So the settings name them (ContainerMeta.Restoring), and a
// start on a node that lacks one says so. The name has the dump's time too: a
// node that was the writer before may still hold the dump of an earlier
// restore, which must not replace the files of a later one. A dump the
// settings do not name is never loaded.

// DatabaseSwapPrefix starts the name of the folder in a site's folder that a
// database's swap passes through: <prefix><service>/{target,new,old}.
const DatabaseSwapPrefix = replaceStagingPrefix + "db-"

// keepFileMax is the largest file a rebuilt database takes over.
const keepFileMax = 1 << 20

// PendingDatabase is a dump that waits for its project's start.
type PendingDatabase struct {
	Service, Kind string
	Path          string // relative to the data root, with slashes
	Bytes         int64
	At            time.Time
	// Note is set for a dump that is not used after all; there is no Path.
	Note string
}

// DatabaseFolder is where a database keeps its data; see
// ext.DatabaseFolder.
type DatabaseFolder struct {
	Folder, Sub string
	Keep, Drop  []string
}

// target is the folder's path below the site's folder.
func (f DatabaseFolder) target() (string, error) {
	if !ValidVolumeFolder(f.Folder) {
		return "", fmt.Errorf("%w: %q is not a folder name", ErrBadPath, f.Folder)
	}
	if f.Sub != "" && (path.Clean(f.Sub) != f.Sub || !filepath.IsLocal(filepath.FromSlash(f.Sub))) {
		return "", fmt.Errorf("%w: %q is not a folder in one", ErrBadPath, f.Sub)
	}
	return path.Join("files", f.Folder, f.Sub), nil
}

func checkDatabaseService(service string) error {
	if _, ok := dbdump.ParseName(dbdump.Entry{Service: service, Kind: "mysql"}.Name()); !ok {
		return fmt.Errorf("%w: %q is not a service's name", ErrBadPath, service)
	}
	return nil
}

func (s *Store) pendingDatabases(site *Site) string {
	return filepath.Join(s.root, dbdump.PendingDir, site.ViewID)
}

// PendingDatabases are the site's dumps that wait, by service, and the notes
// on those that are not used: the ones given up, and those that are not on
// this node. A note beside its dump counts: only the removal of the dump did
// not happen any more.
func (s *Store) PendingDatabases(site *Site) ([]PendingDatabase, error) {
	return pendingDatabases(s.root, site.ViewID)
}

func pendingDatabases(root, viewID string) ([]PendingDatabase, error) {
	dir := filepath.Join(root, dbdump.PendingDir, viewID)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	// After the listing: content that is replaced meanwhile loses its dumps
	// first and the names last, and none of them is missed then.
	names, err := restoringOf(filepath.Join(root, "sites", viewID))
	if err != nil {
		return nil, err
	}
	noted := map[dbdump.Entry]bool{}
	for _, e := range entries {
		if d, ok := dbdump.ParseNote(e.Name()); ok && e.Type().IsRegular() {
			noted[d] = true
		}
	}
	var out []PendingDatabase
	found := map[string]bool{}
	for _, e := range entries {
		d, ok := dbdump.ParseName(e.Name())
		if !ok || d.Reason != "" {
			d, ok = dbdump.ParseNote(e.Name())
		} else if noted[d] {
			continue
		}
		at, named := names[d.Service]
		if !ok || !named || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return nil, err
		}
		if noted[d] {
			note, err := dbdump.ReadNote(dir, d)
			if err != nil {
				return nil, err
			}
			out = append(out, PendingDatabase{Service: d.Service, Kind: d.Kind, At: fi.ModTime(), Note: note})
		} else if dbdump.SameTime(fi.ModTime(), at) {
			out = append(out, PendingDatabase{Service: d.Service, Kind: d.Kind, Bytes: fi.Size(), At: fi.ModTime(),
				Path: path.Join(dbdump.PendingDir, viewID, e.Name())})
		} else {
			continue
		}
		found[d.Service] = true
	}
	for _, service := range slices.Sorted(maps.Keys(names)) {
		if !found[service] {
			out = append(out, PendingDatabase{Service: service, At: names[service], Note: dbdump.MissingNote(service)})
		}
	}
	return out, nil
}

// restoringOf is ContainerMeta.Restoring of the site in siteDir.
func restoringOf(siteDir string) (map[string]time.Time, error) {
	meta, err := readMeta(siteDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNotFound
	}
	if err != nil || meta.Container == nil {
		return nil, err
	}
	return meta.Container.Restoring, nil
}

// setRestoring makes names the databases the site's settings say a dump waits
// for. The caller holds the site lock.
func setRestoring(site *Site, names map[string]time.Time) error {
	meta, err := readMeta(site.dir)
	if errors.Is(err, fs.ErrNotExist) && len(names) == 0 {
		return nil
	}
	if err != nil {
		return err
	}
	if meta.Container == nil {
		meta.Container = &ContainerMeta{}
	}
	if maps.EqualFunc(meta.Container.Restoring, names, time.Time.Equal) {
		return nil
	}
	if len(names) == 0 {
		names = nil
	}
	meta.Container.Restoring = names
	if err := writeMeta(site.dir, meta); err != nil {
		return err
	}
	site.Meta = meta
	return nil
}

// dropRestoring takes the names drop says of the site's settings. The caller
// holds the site lock.
func dropRestoring(site *Site, drop func(service string) bool) error {
	old, err := restoringOf(site.dir)
	if err != nil {
		return err
	}
	names := maps.Clone(old)
	maps.DeleteFunc(names, func(service string, _ time.Time) bool { return drop(service) })
	return setRestoring(site, names)
}

// RecordRestored names in the settings of the sites below root the dumps
// dbdump.HandOver put down for them, and the notes. The error is about the
// sites it could not do that for, whose dumps are not loaded.
//
// It is for a restore of a whole data folder, while no server runs on it: it
// is no op of a store.
func RecordRestored(root string) error {
	sites, err := os.ReadDir(filepath.Join(root, dbdump.PendingDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	errs := []error{err}
	for _, e := range sites {
		if err := recordRestored(root, e.Name()); err != nil {
			errs = append(errs, fmt.Errorf("sites/%s: %w", e.Name(), err))
		}
	}
	return errors.Join(errs...)
}

func recordRestored(root, viewID string) error {
	site := &Site{ViewID: viewID, dir: filepath.Join(root, "sites", viewID)}
	meta, err := readMeta(site.dir)
	if errors.Is(err, fs.ErrNotExist) || err == nil && meta.Mode != ModeContainer {
		return nil
	}
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(filepath.Join(root, dbdump.PendingDir, viewID))
	if err != nil {
		return err
	}
	// What an earlier restore named and this one lacks stays named: that
	// database does run on copied files.
	names := map[string]time.Time{}
	if meta.Container != nil {
		maps.Copy(names, meta.Container.Restoring)
	}
	for _, e := range entries {
		d, ok := dbdump.ParseName(e.Name())
		if !ok {
			d, ok = dbdump.ParseNote(e.Name())
		}
		if !ok || d.Reason != "" || !e.Type().IsRegular() {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			return err
		}
		names[d.Service] = fi.ModTime().UTC()
	}
	return setRestoring(site, names)
}

// WaitingRestore is a site with dumps that wait for its project's next start.
type WaitingRestore struct {
	Site     string // its view ID
	Services []string
}

// WaitingRestores are the sites below root with dumps on this node that can
// still be loaded. They do not move along when another node becomes the
// cluster's writer. The error is about the sites it could not look at.
func WaitingRestores(root string) ([]WaitingRestore, error) {
	sites, err := os.ReadDir(filepath.Join(root, dbdump.PendingDir))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []WaitingRestore
	errs := []error{err}
	for _, e := range sites {
		meta, err := readMeta(filepath.Join(root, "sites", e.Name()))
		if errors.Is(err, fs.ErrNotExist) || err == nil && (meta.Mode != ModeContainer || meta.Deleting()) {
			continue // no project of it will start
		}
		var pending []PendingDatabase
		if err == nil {
			pending, err = pendingDatabases(root, e.Name())
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("sites/%s: %w", e.Name(), err))
		}
		w := WaitingRestore{Site: e.Name()}
		for _, p := range pending {
			if p.Path != "" {
				w.Services = append(w.Services, p.Service)
			}
		}
		if len(w.Services) > 0 {
			out = append(out, w)
		}
	}
	return out, errors.Join(errs...)
}

// NewDatabaseFolder makes an empty folder for the rebuilt database of
// service, outside the site's files, and answers its path relative to the
// data root. f is where it will go, checked now rather than after the
// import. What an interrupted swap left is put right first.
func (s *Store) NewDatabaseFolder(site *Site, service string, f DatabaseFolder) (string, error) {
	target, err := f.target()
	if err != nil {
		return "", err
	}
	if err := checkDatabaseService(service); err != nil {
		return "", err
	}
	o, err := s.begin()
	if err != nil {
		return "", err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	if _, err := unlockedMeta(site); err != nil {
		return "", err
	}
	dir := filepath.Join(s.pendingDatabases(site), service+".new")
	err = o.change(func() error {
		root, err := os.OpenRoot(site.dir)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := settleDatabaseSwap(site, root, service); err != nil {
			return err
		}
		if err := s.reachFolder(site, service, root, target); err != nil {
			return err
		}
		if err := removeUnlocked(dir); err != nil {
			return err
		}
		return os.MkdirAll(dir, 0o700)
	})
	if err != nil {
		return "", err
	}
	return path.Join(dbdump.PendingDir, site.ViewID, service+".new"), nil
}

// SwapDatabaseFolder puts the folder NewDatabaseFolder made, now holding the
// rebuilt database, in the place of f. The files f.Keep names come along from
// the old folder, those f.Drop names are in neither's: a rebuilt server is
// another server. Then the dump and the old folder go.
func (s *Store) SwapDatabaseFolder(site *Site, service string, f DatabaseFolder) error {
	target, err := f.target()
	if err != nil {
		return err
	}
	if err := checkDatabaseService(service); err != nil {
		return err
	}
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	meta, err := unlockedMeta(site)
	if err != nil {
		return err
	}
	if meta.Mode != ModeContainer {
		return errors.New("the site runs no containers any more")
	}
	built := filepath.Join(s.pendingDatabases(site), service+".new")
	return o.change(func() error {
		if fi, err := os.Lstat(built); err != nil {
			return err
		} else if !fi.IsDir() {
			return fmt.Errorf("%w: %s", ErrBadPath, built)
		}
		root, err := os.OpenRoot(site.dir)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := settleDatabaseSwap(site, root, service); err != nil {
			return err
		}
		if err := s.reachFolder(site, service, root, target); err != nil {
			return err
		}
		if err := prepareRebuilt(root, target, built, f); err != nil {
			return err
		}
		swap := DatabaseSwapPrefix + service
		if err := os.MkdirAll(filepath.Join(site.dir, swap), 0o700); err != nil {
			return err
		}
		if err := writeSwapNote(root, swap, target); err != nil {
			return err
		}
		if err := os.Rename(built, filepath.Join(site.dir, swap, "new")); err != nil {
			return err
		}
		if err := root.MkdirAll(path.Dir(target), 0o755); err != nil {
			return err
		}
		if err := root.Rename(target, swap+"/old"); err == nil {
			// Where the file system limits the site's files, there may be no
			// room for both.
			if err := fsx.Out(root, swap+"/old"); err != nil {
				slog.Warn("store: a database's old folder still counts in its site's limit", "site", site.ViewID, "service", service, "err", err)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := moveDatabase(root, swap+"/new", target); err != nil {
			return errors.Join(err, settleDatabaseSwap(site, root, service))
		}
		// The rebuilt database is in place: from here on the dump must not
		// be loaded again, whatever else fails. Without its name it is not.
		if err := dropRestoring(site, func(name string) bool { return name == service }); err != nil {
			return err
		}
		if err := s.removePendingDatabase(site, service); err != nil {
			return err
		}
		return errors.Join(fsx.RemoveAll(root, swap), s.closeFolders(site, service, root))
	})
}

// GiveUpDatabase drops the dump of service: the project starts on the files
// it has. What an interrupted swap set aside is put back first. The note
// stands where the dump was until ForgetDatabaseNotes, so that a start that
// needs another try still says it, and so does the name in the settings, for a
// start on another node.
func (s *Store) GiveUpDatabase(site *Site, service, note string) error {
	return s.endPendingDatabase(site, service, func(dir string, d dbdump.Entry) error {
		return dbdump.WriteNote(dir, d, note)
	})
}

// unusedDumps is how long a dump that SetAsideDatabase took out of use is kept,
// and unusedPerService how many of one database are: each restore can bring the
// next, as large as the database, and they count for no account.
const (
	unusedDumps      = 30 * 24 * time.Hour
	unusedPerService = 2
)

// SetAsideDatabase takes the dump of service out of use, as GiveUpDatabase
// does, for a dump that may hold what the database that is there has lost: it
// stays beside the note, for unusedDumps, and nothing loads it. It stays, too,
// when the site's files are replaced: it may be the only copy of what the backup
// held. Of the service's older ones only the newest stays beside it. It answers
// the dump's path relative to the data root, "" when there was none.
func (s *Store) SetAsideDatabase(site *Site, service, note string) (kept string, err error) {
	err = s.endPendingDatabase(site, service, func(dir string, d dbdump.Entry) error {
		// The dump first: a note beside a dump says that the dump may go.
		from, unused, err := filepath.Join(dir, d.Name()), "", error(nil)
		for at := time.Now(); err == nil; at = at.Add(time.Second) { // the name of another one stays that one's
			unused = d.UnusedName(at)
			_, err = os.Lstat(filepath.Join(dir, unused))
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if err := os.Rename(from, filepath.Join(dir, unused)); err != nil {
			return err
		}
		if err := errors.Join(dbdump.Sync(dir), dbdump.WriteNote(dir, d, note)); err != nil {
			return errors.Join(err, os.Rename(filepath.Join(dir, unused), from))
		}
		kept = path.Join(dbdump.PendingDir, site.ViewID, unused)
		entries, err := os.ReadDir(dir)
		if err := s.removeDumps(site.ViewID, surplusDumps(entries, unused), err); err != nil {
			// This one is set aside. The sweep finds what is too many.
			slog.Error("store: remove the older dumps of a database", "site", site.ViewID, "service", service, "err", err)
		}
		return nil
	})
	return kept, err
}

// endPendingDatabase ends the wait of service's dump without a swap: end does
// so for the dump in the folder dir, when there is one, and what is left of it
// is removed.
func (s *Store) endPendingDatabase(site *Site, service string, end func(dir string, d dbdump.Entry) error) error {
	if err := checkDatabaseService(service); err != nil {
		return err
	}
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	if _, err := unlockedMeta(site); err != nil {
		return err
	}
	return o.change(func() error {
		root, err := os.OpenRoot(site.dir)
		if err != nil {
			return err
		}
		defer root.Close()
		if err := settleDatabaseSwap(site, root, service); err != nil {
			return err
		}
		dir := s.pendingDatabases(site)
		for _, kind := range dbdump.Kinds {
			d := dbdump.Entry{Service: service, Kind: kind}
			if _, err := os.Lstat(filepath.Join(dir, d.Name())); errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err := end(dir, d); err != nil {
				return err
			}
		}
		return errors.Join(s.removePendingDatabase(site, service), s.closeFolders(site, service, root))
	})
}

// ForgetDatabaseNotes removes the notes GiveUpDatabase, SetAsideDatabase and a
// restore left, each with the dump it is on, should that still be there, and
// the names of the databases no dump waits for here: a start has said it all.
func (s *Store) ForgetDatabaseNotes(site *Site) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	if _, err := unlockedMeta(site); err != nil {
		return err
	}
	pending, err := s.PendingDatabases(site)
	if err != nil {
		return err
	}
	waits := map[string]bool{}
	for _, p := range pending {
		waits[p.Service] = p.Path != ""
	}
	dir := s.pendingDatabases(site)
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return o.change(func() error {
		// First: a note without a name is not said again.
		if err := dropRestoring(site, func(service string) bool { return !waits[service] }); err != nil {
			return err
		}
		for _, e := range entries {
			d, ok := dbdump.ParseNote(e.Name())
			if !ok {
				continue
			}
			if err := s.removePendingDatabase(site, d.Service); err != nil {
				return err
			}
			if err := os.Remove(filepath.Join(dir, e.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
		os.Remove(dir) // another database's dump may still wait in it
		return nil
	})
}

// writeSwapNote writes where the folder a swap is about to set aside belongs.
// It is on the disk, with its folder, before anything moves: after a power
// loss it is all that says so. Its last byte is a newline, which a note cut
// short lacks.
func writeSwapNote(root *os.Root, swap, target string) error {
	note := swap + "/target"
	if err := root.WriteFile(note, []byte(target+"\n"), 0o600); err != nil {
		return err
	}
	return errors.Join(syncFile(root, note), syncDir(root, swap), syncDir(root, "."))
}

// readSwapNote is the target a swap's note names.
func readSwapNote(root *os.Root, swap string) (string, error) {
	b, err := root.ReadFile(swap + "/target")
	if err != nil {
		return "", err
	}
	target, whole := strings.CutSuffix(string(b), "\n")
	if !whole || !strings.HasPrefix(target, "files/") || path.Clean(target) != target || !filepath.IsLocal(filepath.FromSlash(target)) {
		return "", errors.New("it names no folder")
	}
	return target, nil
}

// moveDatabase moves a database's folder in among the site's files, where the
// file system may count and limit them.
func moveDatabase(root *os.Root, from, target string) error {
	return fsx.Into(root, from, root, target, func() error { return root.Rename(from, target) })
}

// settleDatabaseSwap finishes or undoes a swap that did not come to its end:
// a folder set aside goes back when nothing took its place. It removes one
// only when the rebuilt folder has surely taken its place; otherwise it may be
// the last copy of the database, and a person has to look. The caller holds
// the site lock; root is the site's folder.
func settleDatabaseSwap(site *Site, root *os.Root, service string) error {
	swap := DatabaseSwapPrefix + service
	there := func(p string) (bool, error) {
		_, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return err == nil, err
	}
	old, err := there(swap + "/old")
	if err != nil {
		return err
	}
	if !old {
		return fsx.RemoveAll(root, swap) // nothing was set aside
	}
	target, err := readSwapNote(root, swap)
	if err != nil {
		return fmt.Errorf("%s/old holds the folder of a database, and where it belongs cannot be read: %w", swap, err)
	}
	live, err := there(target)
	if err != nil {
		return err
	}
	if !live {
		if err := moveDatabase(root, swap+"/old", target); err != nil {
			return fmt.Errorf("put the database's folder back: %w", err)
		}
		return fsx.RemoveAll(root, swap)
	}
	if waits, err := there(swap + "/new"); err != nil {
		return err
	} else if waits {
		return fmt.Errorf("%s/old holds the folder of a database, and something else took its place in %s", swap, target)
	}
	return fsx.RemoveAll(root, swap)
}

// removePendingDatabase removes the dump of service and what was built from
// it, and the site's folder of them once it is empty.
func (s *Store) removePendingDatabase(site *Site, service string) error {
	dir := s.pendingDatabases(site)
	for _, kind := range dbdump.Kinds {
		if err := os.Remove(filepath.Join(dir, dbdump.Entry{Service: service, Kind: kind}.Name())); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	if err := removeUnlocked(filepath.Join(dir, service+".new")); err != nil {
		return err
	}
	os.Remove(dir) // another database's dump may still wait in it
	return nil
}

// dropWaitingDatabases removes what waits for the site's databases, and what is
// built from it: all but the dumps SetAsideDatabase kept. The caller holds the
// site lock.
func (s *Store) dropWaitingDatabases(site *Site) error {
	dir := s.pendingDatabases(site)
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	errs := []error{err}
	for _, e := range entries {
		if _, unused := dbdump.ParseUnused(e.Name()); !unused {
			errs = append(errs, removeUnlocked(filepath.Join(dir, e.Name())))
		}
	}
	os.Remove(dir) // unless a dump is kept in it
	return errors.Join(errs...)
}

// databaseSwaps are the names of the folders a swap set a database aside in,
// in the site's folder.
func databaseSwaps(folder *os.Root) ([]string, error) {
	entries, err := fs.ReadDir(folder.FS(), ".")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), DatabaseSwapPrefix) {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// expectDatabases is for when all of the site's content is about to be
// replaced, which checkClear allowed: what waits for its databases, and what
// a swap set aside, belongs to files that go. It answers the names of the
// dumps in the folder dumps ("" for none), which takeDumps lets wait, and
// they alone, once the content is in place.
//
// Until then the settings name the old ones and the new ones. So every end of
// the replacement in between is one a start can tell: it finds a name without
// a dump, and says that the database runs on the copied files. The caller
// holds the site lock.
func (s *Store) expectDatabases(site *Site, dumps string) (names map[string]time.Time, err error) {
	folder, err := os.OpenRoot(site.dir)
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	aside, err := databaseSwaps(folder)
	if err != nil {
		return nil, err
	}
	if dumps != "" {
		if names, err = dateDumps(dumps); err != nil {
			return nil, err
		}
		if err := os.MkdirAll(filepath.Join(s.root, dbdump.PendingDir), 0o700); err != nil {
			return nil, err
		}
	}
	old, err := restoringOf(site.dir)
	if err != nil {
		return nil, err
	}
	both := map[string]time.Time{}
	maps.Copy(both, old)
	maps.Copy(both, names)
	if err := setRestoring(site, both); err != nil {
		return nil, err
	}
	for _, name := range aside {
		if err := fsx.RemoveAll(folder, name); err != nil {
			return nil, err
		}
	}
	return names, s.dropWaitingDatabases(site)
}

// dateDumps gives the dumps and notes in dir the time they begin to wait, and
// answers it by service. The runtime loads a dump only while the project has not
// started, and the database's files have not changed, since then. That is now:
// a start that ended while the restore was still being read was one on the
// files before.
func dateDumps(dir string) (map[string]time.Time, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	names := map[string]time.Time{}
	for _, e := range entries {
		p := filepath.Join(dir, e.Name())
		if err := errors.Join(os.Chtimes(p, now, now), dbdump.Sync(p)); err != nil {
			return nil, err
		}
		d, ok := dbdump.ParseName(e.Name())
		if !ok {
			d, ok = dbdump.ParseNote(e.Name())
		}
		if ok {
			names[d.Service] = now
		}
	}
	return names, dbdump.Sync(dir)
}

// takeDumps lets the dumps in the folder dumps ("" for none) wait, and makes
// names, which expectDatabases answered for them, the only ones. The caller
// holds the site lock.
func (s *Store) takeDumps(site *Site, dumps string, names map[string]time.Time) error {
	if dumps != "" {
		pending := s.pendingDatabases(site)
		if _, err := os.Lstat(pending); errors.Is(err, fs.ErrNotExist) {
			if err := os.Rename(dumps, pending); err != nil {
				return err
			}
		} else { // a dump is kept there: into the same folder, one by one
			entries, err := os.ReadDir(dumps)
			if err != nil {
				return err
			}
			for _, e := range entries {
				if err := os.Rename(filepath.Join(dumps, e.Name()), filepath.Join(pending, e.Name())); err != nil {
					return err
				}
			}
			if err := dbdump.Sync(pending); err != nil {
				return err
			}
		}
		if err := errors.Join(dbdump.Sync(filepath.Dir(pending)), dbdump.Sync(s.root)); err != nil {
			return err
		}
	}
	return setRestoring(site, names)
}

// staleDumps is how old the dumps a backup read, or began to build, are when
// the sweep takes them for left behind: far more than a backup takes.
const staleDumps = 24 * time.Hour

// PruneDatabaseDumps removes the dumps nobody needs any more: those of a
// backup that ended without removing them, and those that wait for a site
// that is gone or runs no containers now; and of a container site those its
// settings do not name, the folders of rebuilds that ended without a swap, each
// as large as its database, and the dumps that are out of use for longer than
// unusedDumps. A locked site keeps its own.
func (s *Store) PruneDatabaseDumps(now time.Time) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	waiting, errs := s.pruneLeftDumps(now)
	for _, view := range waiting {
		site, err := s.ByViewID(view)
		switch {
		case errors.Is(err, ErrNotFound):
			errs = append(errs, removeUnlocked(filepath.Join(s.root, dbdump.PendingDir, view)))
		case err != nil:
			errs = append(errs, err) // unknown is not gone
		case site.Meta.Locked != nil:
		case site.Meta.Mode != ModeContainer:
			errs = append(errs, s.dropPendingDatabases(site))
		default:
			errs = append(errs, s.dropUnneeded(site, now))
		}
	}
	return errors.Join(errs...)
}

// PruneFollowerDumps is PruneDatabaseDumps on a cluster's follower, which runs
// no sweep. One that was the writer before may have dumps that still wait, or
// are kept. They are its own: replication brings no dump and removes none, and
// each is a whole database in plain text. It keeps the ones that can be loaded
// should this node be the writer again, and those out of use for their time.
// What a swap left in the site's folder is the writer's to put right. No
// project runs here and nothing is restored, so it needs no lock. On any other
// node it does nothing.
func (s *Store) PruneFollowerDumps(now time.Time) error {
	if !s.Follower() {
		return nil
	}
	waiting, errs := s.pruneLeftDumps(now)
	for _, view := range waiting {
		meta, err := readMeta(filepath.Join(s.root, "sites", view))
		if err != nil && !errors.Is(err, fs.ErrNotExist) || err == nil && meta.Held() {
			errs = append(errs, err) // unknown is not gone
			continue
		}
		if err != nil {
			if lost := CheckDeleted(s.root, view); lost != nil {
				errs = append(errs, lost) // nor is a site whose disk is not there
				continue
			}
		}
		// None of a deleted site's is loaded any more, even while something
		// of it is left on the writer.
		if err != nil || meta.Mode != ModeContainer || meta.Deleting() {
			errs = append(errs, removeUnlocked(filepath.Join(s.root, dbdump.PendingDir, view)))
			continue
		}
		names, err := s.unneeded(view, now, 0)
		errs = append(errs, s.removeDumps(view, names, err))
	}
	return errors.Join(errs...)
}

// pruneLeftDumps removes what a backup that ended left behind, and answers
// the sites that have a folder of waiting dumps.
func (s *Store) pruneLeftDumps(now time.Time) (waiting []string, errs []error) {
	if fi, err := os.Stat(filepath.Join(s.root, dbdump.Dir)); err == nil && now.Sub(fi.ModTime()) > staleDumps {
		errs = append(errs, os.RemoveAll(filepath.Join(s.root, dbdump.Dir)))
	}
	if entries, err := os.ReadDir(s.tmpDir()); err == nil {
		for _, e := range entries {
			if fi, err := e.Info(); err == nil && e.IsDir() && strings.HasPrefix(e.Name(), dbdump.TempPrefix) && now.Sub(fi.ModTime()) > staleDumps {
				errs = append(errs, os.RemoveAll(filepath.Join(s.tmpDir(), e.Name())))
			}
		}
	}
	entries, err := os.ReadDir(filepath.Join(s.root, dbdump.PendingDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		errs = append(errs, err)
	}
	if len(entries) > 0 {
		_, err := os.Stat(s.sitesDir())
		if err = cmp.Or(CheckSites(s.root), err); err != nil {
			return nil, append(errs, err) // no site is gone because nobody can look
		}
	}
	for _, e := range entries {
		waiting = append(waiting, e.Name())
	}
	return waiting, errs
}

// dropPendingDatabases gives up every dump that waits for the site, unless it
// runs containers again.
func (s *Store) dropPendingDatabases(site *Site) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	meta, err := readMeta(site.dir)
	if err != nil || meta.Mode == ModeContainer || meta.Locked != nil {
		return err
	}
	return o.change(func() error {
		root, err := os.OpenRoot(site.dir)
		if err != nil {
			return err
		}
		defer root.Close()
		aside, err := databaseSwaps(root)
		if err != nil {
			return err
		}
		for _, name := range aside {
			if err := settleDatabaseSwap(site, root, strings.TrimPrefix(name, DatabaseSwapPrefix)); err != nil {
				return err
			}
		}
		return removeUnlocked(s.pendingDatabases(site))
	})
}

// unneeded are the names in the site's folder of waiting dumps that nothing
// needs: a dump or a note its settings do not name, or name with another time;
// a dump SetAsideDatabase kept whose time, which its name says, is over, or
// that has too many beside it; and a folder NewDatabaseFolder made that nothing
// is built in any more: after rebuilds, for an import takes hours at most, and
// the next one makes its own.
func (s *Store) unneeded(viewID string, now time.Time, rebuilds time.Duration) ([]string, error) {
	entries, err := os.ReadDir(filepath.Join(s.root, dbdump.PendingDir, viewID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := restoringOf(filepath.Join(s.root, "sites", viewID))
	if err != nil {
		return nil, err
	}
	out := surplusDumps(entries, "")
	for _, e := range entries {
		if at, unused := dbdump.ParseUnused(e.Name()); unused {
			if now.Sub(at) > unusedDumps && !slices.Contains(out, e.Name()) {
				out = append(out, e.Name())
			}
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		if e.IsDir() {
			if strings.HasSuffix(e.Name(), ".new") && now.Sub(fi.ModTime()) >= rebuilds {
				out = append(out, e.Name())
			}
			continue
		}
		if d, ok := dbdump.ParseName(e.Name()); ok {
			if at, named := names[d.Service]; !named || !dbdump.SameTime(fi.ModTime(), at) {
				out = append(out, e.Name())
			}
		} else if d, ok := dbdump.ParseNote(e.Name()); ok {
			if _, named := names[d.Service]; !named {
				out = append(out, e.Name())
			}
		}
	}
	return out, nil
}

// dropUnneeded removes what unneeded names.
func (s *Store) dropUnneeded(site *Site, now time.Time) error {
	if names, err := s.unneeded(site.ViewID, now, staleDumps); err != nil || len(names) == 0 {
		return err
	}
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	if _, err := unlockedMeta(site); err != nil {
		return err
	}
	return o.change(func() error {
		// Again: a start may have made its own since, or a restore.
		names, err := s.unneeded(site.ViewID, now, staleDumps)
		return s.removeDumps(site.ViewID, names, err)
	})
}

// surplusDumps names the dumps SetAsideDatabase kept beyond the newest
// unusedPerService of their service. just is one that stays whatever its date
// says, "" for none.
func surplusDumps(entries []fs.DirEntry, just string) (names []string) {
	byService := map[string][]string{}
	when := map[string]time.Time{}
	for _, e := range entries {
		if at, unused := dbdump.ParseUnused(e.Name()); unused {
			service, _, _ := strings.Cut(e.Name(), ".")
			byService[service] = append(byService[service], e.Name())
			when[e.Name()] = at
		}
	}
	for _, all := range byService {
		slices.SortFunc(all, func(a, b string) int {
			if (a == just) != (b == just) {
				if a == just {
					return -1
				}
				return 1
			}
			return when[b].Compare(when[a])
		})
		names = append(names, all[min(len(all), unusedPerService):]...)
	}
	return names
}

// removeDumps removes names of the site's folder of dumps, and the folder once
// it is empty; err is what is known to be wrong before.
func (s *Store) removeDumps(viewID string, names []string, err error) error {
	dir := filepath.Join(s.root, dbdump.PendingDir, viewID)
	errs := []error{err}
	for _, n := range names {
		err := removeUnlocked(filepath.Join(dir, n))
		errs = append(errs, err)
		if at, unused := dbdump.ParseUnused(n); unused && err == nil {
			service, _, _ := strings.Cut(n, ".")
			slog.Info("store: removed a database's dump that was out of use: it was too old, or two newer ones are kept",
				"site", viewID, "service", service, "set_aside", at.UTC().Format(time.RFC3339))
		}
	}
	os.Remove(dir) // a dump may still wait in it
	return errors.Join(errs...)
}

// reachFolder refuses rel when one of its folders is there and is anything
// but a folder: a link would lead elsewhere. A folder the project locked its
// owner out of is opened: the project runs as Sitebin's own user, and what is
// locked can neither be read nor moved. It stays open while the database is
// rebuilt, and closeFolders ends that.
func (s *Store) reachFolder(site *Site, service string, root *os.Root, rel string) error {
	p := ""
	for _, part := range strings.Split(rel, "/") {
		p = path.Join(p, part)
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return fmt.Errorf("%w: %s is not a folder", ErrBadPath, p)
		}
		if fi.Mode().Perm()&0o700 == 0o700 {
			continue
		}
		lock := fsx.UnlockEntry(root, p, fi)
		if lock == nil { // not Sitebin's own, or another folder since
			return &fs.PathError{Op: "chmod", Path: p, Err: fs.ErrPermission}
		}
		key := [2]string{site.ViewID, service}
		s.mu.Lock()
		s.opened[key] = append(s.opened[key], lock)
		s.mu.Unlock()
	}
	return nil
}

// closeFolders gives the folders a rebuild of service opened their permissions
// back, the innermost first. One that something else took the place of, the
// rebuilt database first of all, is left alone, and so is one whose
// permissions somebody set since.
func (s *Store) closeFolders(site *Site, service string, root *os.Root) error {
	key := [2]string{site.ViewID, service}
	s.mu.Lock()
	opened := s.opened[key]
	delete(s.opened, key)
	s.mu.Unlock()
	var errs []error
	for _, lock := range slices.Backward(opened) {
		errs = append(errs, lock(root))
	}
	return errors.Join(errs...)
}

// prepareRebuilt takes f.Drop out of the folder built and brings f.Keep over
// from the folder it replaces, target of the site's folder root.
func prepareRebuilt(root *os.Root, target, built string, f DatabaseFolder) error {
	if err := os.Chmod(built, 0o700); err != nil { // the import wrote it
		return err
	}
	to, err := os.OpenRoot(built)
	if err != nil {
		return err
	}
	defer to.Close()
	from, err := root.OpenRoot(target)
	if errors.Is(err, fs.ErrNotExist) {
		return dropAll(to, f.Drop)
	}
	if err != nil {
		return err
	}
	defer from.Close()
	entries, err := fs.ReadDir(from.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		kept := slices.ContainsFunc(f.Keep, func(p string) bool { ok, _ := path.Match(p, e.Name()); return ok })
		if !kept || !e.Type().IsRegular() {
			continue
		}
		if err := copySmall(from, to, e.Name()); err != nil {
			return fmt.Errorf("keep %s: %w", e.Name(), err)
		}
	}
	// Last, so that no pattern can bring one back.
	return dropAll(to, f.Drop)
}

func dropAll(root *os.Root, names []string) error {
	for _, n := range names {
		if err := fsx.RemoveAll(root, n); err != nil {
			return err
		}
	}
	return nil
}

// copySmall copies the regular file name from one folder to the other; one
// larger than keepFileMax stays behind, and one its owner may not read: the
// server could not read it either.
func copySmall(from, to *os.Root, name string) error {
	in, fi, err := fsx.OpenRegular(from, name)
	if errors.Is(err, fs.ErrPermission) || errors.Is(err, fsx.ErrNotRegular) {
		return nil
	}
	if err != nil {
		return err
	}
	defer in.Close()
	if fi.Size() > keepFileMax {
		return nil
	}
	if err := fsx.RemoveAll(to, name); err != nil {
		return err
	}
	out, err := to.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, fi.Mode().Perm()|0o600)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, io.LimitReader(in, keepFileMax))
	return errors.Join(err, out.Close())
}
