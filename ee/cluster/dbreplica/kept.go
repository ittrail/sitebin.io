//go:build ee

package dbreplica

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

// Kept is a copy of a database that is out of use and stays for a while,
// because it may hold transactions that no other copy has:
// <Dir>/<site>/<folder>/<Name>. What is known of it lies in the file
// <Name>.json beside it.
type Kept struct {
	Folder string    `json:"-"`
	Name   string    `json:"-"` // kept-<the day it went out of use>-<8 hex>
	Why    Reason    `json:"why"`
	Waits  bool      `json:"waits,omitempty"` // until a person decides, or its long time is over; otherwise for a short time
	Since  time.Time `json:"since,omitzero"`  // when it went out of use; never set again
	Set    string    `json:"set,omitempty"`   // its GTID set, when its server could be asked
	Told   time.Time `json:"told,omitzero"`   // when the operator was told that it waits
	Warned time.Time `json:"warned,omitzero"` // and that its time ends
	Stay   Reason    `json:"stay,omitempty"`  // what keeps it past its time
	Freed  time.Time `json:"freed,omitzero"`  // when that ended
	Lacks  string    `json:"lacks,omitempty"` // what of its primary's it had received and never applied, as NoteNotApplied has it
}

const (
	keptPrefix = "kept-"
	gonePrefix = "gone-" // before the name of a copy that is being removed
	keptDate   = "20060102"
	noteSuffix = ".json"
	dataPrefix = "d-"
)

var keptRe = regexp.MustCompile(`^kept-[0-9]{8}-[0-9a-f]{8}$`)

// ValidKept reports whether name can be the name of a kept copy.
func ValidKept(name string) bool { return keptRe.MatchString(name) }

// Data is the name the copy had while it was in use, "d-<8 hex>".
func (k Kept) Data() string { return dataOf(k.Name) }

func errNotKept(name string) error {
	return fmt.Errorf("dbreplica: %q does not name a kept copy", name)
}

func dataOf(name string) string { return dataPrefix + name[strings.LastIndexByte(name, '-')+1:] }

// LockCopies makes the caller the only one in this process that moves or
// removes copies of the site's databases, until unlock. A command in another
// process does not see it: it renames a copy before it does anything else, so
// that whoever comes second does not find it.
func LockCopies(site string) (unlock func()) {
	mu, _ := copyLocks.LoadOrStore(site, new(sync.Mutex))
	mu.(*sync.Mutex).Lock()
	return mu.(*sync.Mutex).Unlock
}

var copyLocks sync.Map // site → *sync.Mutex; one small entry per site whose copies were ever touched

// NoteKept writes down what k says of the copy data, "d-<8 hex>", which is
// about to go out of use, and answers the name it gets by that. It moves
// nothing. The note is durable once there is no error, so a copy that is
// renamed afterwards always has one.
//
// A note that is there for data already, from a try that was cut, keeps its
// name, its date and what its operator was told, and its GTID set when k has
// none; a copy that has only a short time by it does not begin to wait. When it
// cannot be read, that is an error, and it stays.
func NoteKept(dataDir, site, folder, data string, k Kept) (name string, err error) {
	if !dataRe.MatchString(data) {
		return "", fmt.Errorf("dbreplica: %q does not name a copy", data)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return noteKept(root, site, folder, data, k)
}

func noteKept(root *os.Root, site, folder, data string, k Kept) (string, error) {
	hex := strings.TrimPrefix(data, dataPrefix)
	name := keptPrefix + k.Since.UTC().Format(keptDate) + "-" + hex
	entries, err := readDir(root, path.Join(Dir, site, folder))
	if err != nil {
		return "", err
	}
	for _, e := range entries {
		if n := strings.TrimSuffix(e.Name(), noteSuffix); ValidKept(n) && strings.HasSuffix(n, "-"+hex) {
			name = n
			break
		}
	}
	old, ok, err := readNote(root, site, folder, name)
	if err != nil {
		return "", err
	}
	if ok {
		if !old.Since.IsZero() {
			k.Since = old.Since
		}
		if k.Set == "" {
			k.Set = old.Set
		}
		if k.Lacks == "" {
			k.Lacks = old.Lacks
		}
		k.Waits = k.Waits && old.Waits
		k.Told, k.Warned, k.Stay, k.Freed = old.Told, old.Warned, old.Stay, old.Freed
	}
	b, err := json.Marshal(k)
	if err != nil {
		return "", err
	}
	if _, err := writeDurable(root, notePath(site, folder, name), append(b, '\n')); err != nil {
		return "", err
	}
	return name, nil
}

// Keep puts the copy data out of use: NoteKept, then the rename to the name it
// answers. Both are durable once there is no error; after one, or a crash, the
// same call finishes it. A copy that is not there, and was not renamed before,
// is an error.
func Keep(dataDir, site, folder, data string, k Kept) error {
	if !dataRe.MatchString(data) {
		return fmt.Errorf("dbreplica: %q does not name a copy", data)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	dir := path.Join(Dir, site, folder)
	there, err := lies(root, path.Join(dir, data))
	if err != nil {
		return err
	}
	if !there {
		entries, err := readDir(root, dir)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(entries, func(e fs.DirEntry) bool {
			return !e.Type().IsRegular() && ValidKept(e.Name()) && strings.HasSuffix(e.Name(), "-"+strings.TrimPrefix(data, dataPrefix))
		}) {
			return fmt.Errorf("dbreplica: %s/%s has no copy %s", site, folder, data)
		}
	}
	name, err := noteKept(root, site, folder, data, k)
	if err != nil {
		return err
	}
	if there {
		switch taken, err := lies(root, path.Join(dir, name)); {
		case err != nil:
			return err
		case taken:
			return fmt.Errorf("dbreplica: %s/%s has a copy %s already", site, folder, name)
		}
		if err := retry(func() error { return root.Rename(path.Join(dir, data), path.Join(dir, name)) }); err != nil {
			return err
		}
	}
	return syncDir(root, dir)
}

// ListCopies lists the copies of a database that were not put out of use, "d-<8
// hex>", by name: the one its record names, and what else is beside it.
func ListCopies(dataDir, site, folder string) ([]string, error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	if err := ownFolder(root, site, folder); err != nil {
		return nil, err
	}
	return folders(root, path.Join(Dir, site, folder), dataRe.MatchString)
}

// ListKept lists the kept copies of a site's databases by folder and name. One
// without a readable note is in it as a copy that waits, since nobody knows
// when. With an error the list has what could be read.
func ListKept(dataDir, site string) ([]Kept, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names, err := folders(root, path.Join(Dir, site), ValidFolder)
	errs := []error{err}
	var out []Kept
	for _, folder := range names {
		if err := ownFolder(root, site, folder); err != nil {
			errs = append(errs, err)
			continue
		}
		copies, err := folders(root, path.Join(Dir, site, folder), ValidKept)
		errs = append(errs, err)
		for _, name := range copies {
			k, ok, err := readNote(root, site, folder, name)
			errs = append(errs, err)
			if !ok {
				k = Kept{Waits: true}
			}
			k.Folder, k.Name = folder, name
			out = append(out, k)
		}
	}
	return out, errors.Join(errs...)
}

// RemoveKept removes a kept copy. It is renamed first, so that it is a kept
// copy no more before anything of it is missing; its note goes last. After an
// error, or a crash, the same call finishes it. One that is not there is no
// error.
func RemoveKept(dataDir, site, folder, name string) error {
	if err := SetGone(dataDir, site, folder, name); err != nil {
		return err
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	gone := path.Join(Dir, site, folder, gonePrefix+name)
	if err := retry(func() error { return root.RemoveAll(gone) }); err != nil {
		return err
	}
	return remove(root, notePath(site, folder, name))
}

// SetGone is the first step of RemoveKept: the rename, after which this is no
// kept copy any more. It is durable once there is no error, and quick, so that
// LockCopies need not be held while RemoveKept does the rest.
func SetGone(dataDir, site, folder, name string) error {
	if !ValidKept(name) {
		return errNotKept(name)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := ownFolder(root, site, folder); err != nil {
		return err
	}
	dir := path.Join(Dir, site, folder)
	gone := path.Join(dir, gonePrefix+name)
	there, err := lies(root, path.Join(dir, name))
	if err != nil {
		return err
	}
	if there {
		// One of that name is what an earlier removal left.
		if err := retry(func() error { return root.RemoveAll(gone) }); err != nil {
			return err
		}
		if err := retry(func() error { return root.Rename(path.Join(dir, name), gone) }); err != nil {
			return err
		}
	}
	if err := syncDir(root, dir); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// ownFolder refuses a site's folder, or one of its database folders, that is a
// link: what lies behind it is somebody else's, maybe the site's own files, and
// nothing there is taken for a copy. One that is not there is no error.
func ownFolder(root *os.Root, site, folder string) error {
	for _, rel := range []string{path.Join(Dir, site), path.Join(Dir, site, folder)} {
		var fi fs.FileInfo
		ok, err := present(root, rel, func() (err error) {
			fi, err = root.Lstat(rel)
			return err
		})
		if err != nil {
			return err
		}
		if ok && !fi.IsDir() {
			return fmt.Errorf("dbreplica: %s is a link or no folder, and nothing in it is touched", rel)
		}
	}
	return nil
}

// ListUnknown lists what is a folder, or a link, beside the copies of a site's
// databases and has a name that no copy has, as "<folder>/<name>". Nothing
// removes one while the site is there.
func ListUnknown(dataDir, site string) ([]string, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names, err := folders(root, path.Join(Dir, site), ValidFolder)
	errs := []error{err}
	var out []string
	for _, folder := range names {
		if err := ownFolder(root, site, folder); err != nil {
			errs = append(errs, err)
			continue
		}
		unknown, err := folders(root, path.Join(Dir, site, folder), func(name string) bool {
			return name != AccountFolder && !dataRe.MatchString(name) && !ValidKept(strings.TrimPrefix(name, gonePrefix))
		})
		errs = append(errs, err)
		for _, name := range unknown {
			out = append(out, folder+"/"+name)
		}
	}
	return out, errors.Join(errs...)
}

// ListCutRemovals lists the copies of a site's databases of which RemoveKept has
// not removed everything, by folder and name. They are no kept copies any more:
// the same call finishes each. Only Folder and Name are set.
func ListCutRemovals(dataDir, site string) ([]Kept, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	names, err := folders(root, path.Join(Dir, site), ValidFolder)
	errs := []error{err}
	var out []Kept
	for _, folder := range names {
		if err := ownFolder(root, site, folder); err != nil {
			errs = append(errs, err)
			continue
		}
		entries, err := readDir(root, path.Join(Dir, site, folder))
		errs = append(errs, err)
		copies, cut := map[string]bool{}, map[string]bool{}
		for _, e := range entries {
			name, gone := strings.CutPrefix(e.Name(), gonePrefix)
			note, isNote := strings.CutSuffix(name, noteSuffix)
			switch file := e.Type().IsRegular(); {
			case !file && gone && ValidKept(name), file && isNote && !gone && ValidKept(note):
				cut[note] = true
			case !file:
				copies[name] = true
			}
		}
		for _, name := range slices.Sorted(maps.Keys(cut)) {
			// A note may also have been written for a copy that is about to go
			// out of use.
			if !copies[name] && !copies[dataOf(name)] {
				out = append(out, Kept{Folder: folder, Name: name})
			}
		}
	}
	return out, errors.Join(errs...)
}

// CopySize is how many bytes the files of a copy hold: data is a record's Data
// or the name of a kept copy.
func CopySize(dataDir, site, folder, data string) (int64, error) {
	if !copyRe.MatchString(data) {
		return 0, fmt.Errorf("dbreplica: %q does not name a copy", data)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return 0, err
	}
	defer root.Close()
	var size int64
	err = fs.WalkDir(root.FS(), path.Join(Dir, site, folder, data), func(_ string, e fs.DirEntry, err error) error {
		if err != nil || !e.Type().IsRegular() {
			return err
		}
		fi, err := e.Info()
		if errors.Is(err, fs.ErrNotExist) {
			return nil // its server removed it meanwhile
		}
		if err == nil {
			size += fi.Size()
		}
		return err
	})
	return size, err
}

func notePath(site, folder, name string) string {
	return path.Join(Dir, site, folder, name+noteSuffix)
}

// readNote reads the note of a kept copy; false when there is none, or none that
// says anything. After an error nobody knows.
func readNote(root *os.Root, site, folder, name string) (Kept, bool, error) {
	var b []byte
	rel := notePath(site, folder, name)
	ok, err := present(root, rel, func() (err error) {
		b, err = root.ReadFile(rel)
		return err
	})
	var k Kept
	if !ok || json.Unmarshal(b, &k) != nil {
		return Kept{}, false, err
	}
	// Only a note that says why may say that nobody has to decide.
	if k.Why == "" {
		k.Waits = true
	}
	return k, true, nil
}

// lies reports whether something lies at rel, whatever it is.
func lies(root *os.Root, rel string) (bool, error) {
	return present(root, rel, func() error {
		_, err := root.Lstat(rel)
		return err
	})
}
