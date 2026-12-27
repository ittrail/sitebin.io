//go:build ee

package dbreplica

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"runtime"
	"slices"
	"strings"
	"syscall"
)

func load(root *os.Root, site, folder string) (Record, bool, error) {
	rel := recordPath(site, folder)
	var b []byte
	ok, err := present(root, rel, func() (err error) {
		b, err = root.ReadFile(rel)
		return err
	})
	if !ok {
		return Record{}, false, err
	}
	r, err := parse(b, folder)
	if err != nil {
		return Record{}, false, fmt.Errorf("dbreplica: %s %w: %w", rel, ErrInvalid, err)
	}
	return r, true, nil
}

// ErrInvalid is what Load's error is of a record that was read and says nothing a
// version like this one could go by. Reading it again does not help.
var ErrInvalid = errors.New("is not valid")

// parse reads the record of a folder.
func parse(b []byte, folder string) (r Record, err error) {
	if err = json.Unmarshal(b, &r); err == nil {
		err = r.check()
	}
	if err == nil && r.Folder != folder {
		err = fmt.Errorf("it is the record of %q", r.Folder)
	}
	return r, err
}

// siteRecords reads a site's records.
func siteRecords(root *os.Root, site string) SiteRecords {
	names, err := folders(root, path.Join(Dir, site), ValidFolder)
	if err != nil {
		return SiteRecords{Err: err}
	}
	var s SiteRecords
	var errs []error
	for _, folder := range names {
		r, ok, err := load(root, site, folder)
		if err != nil {
			errs = append(errs, err)
			s.Unreadable = append(s.Unreadable, folder)
		}
		if ok {
			s.Records = append(s.Records, r)
		}
	}
	s.Err = errors.Join(errs...)
	return s
}

// folders lists the entries of the folder rel with a valid name, sorted;
// none when it is not there. Files are left out: no record can lie below one.
func folders(root *os.Root, rel string, valid func(string) bool) ([]string, error) {
	entries, err := readDir(root, rel)
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if !e.Type().IsRegular() && valid(e.Name()) {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names, nil
}

// readDir reads the folder rel, in no order; nothing when it is not there.
func readDir(root *os.Root, rel string) ([]fs.DirEntry, error) {
	var d *os.File
	ok, err := present(root, rel, func() (err error) {
		d, err = root.Open(rel)
		return err
	})
	if !ok {
		return nil, err
	}
	defer d.Close()
	entries, err := d.ReadDir(-1)
	if err != nil {
		return nil, fmt.Errorf("dbreplica: %s: %w", rel, err)
	}
	return entries, nil
}

// present runs fn, which opens, reads or removes rel, and reports whether rel
// was there. That it is not there is no error; everything else is, also a link
// on the way that leads nowhere: what is behind it is hidden, not gone.
func present(root *os.Root, rel string, fn func() error) (bool, error) {
	for range 5 {
		err := retry(fn)
		if err == nil {
			return true, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return false, fmt.Errorf("dbreplica: %w", err)
		}
		if gone, err := isGone(root, rel); gone || err != nil {
			return false, err
		}
		// Somebody made it in the meantime.
	}
	return false, fmt.Errorf("dbreplica: %s comes and goes", rel)
}

// isGone reports whether rel, or a folder it is in, is not there. Its errors
// never match fs.ErrNotExist.
func isGone(root *os.Root, rel string) (bool, error) {
	p := "."
	for seg := range strings.SplitSeq(rel, "/") {
		p = path.Join(p, seg)
		fi, err := root.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			return true, nil
		}
		if err == nil && !fi.IsDir() && !fi.Mode().IsRegular() {
			_, err = root.Stat(p)
		}
		if err != nil {
			return false, fmt.Errorf("dbreplica: %s leads nowhere: %v", p, err)
		}
	}
	return false, nil
}

// fsync is a variable so that the tests can watch it and make it fail.
var fsync = func(f *os.File) error { return f.Sync() }

// writeDurable puts data in the place of the file rel: a new file beside it is
// written, synced and renamed, then the folder is synced. Missing folders below
// cluster/node are made. replaced says whether rel is the new file now; with an
// error it is, but a power loss may undo it.
func writeDurable(root *os.Root, rel string, data []byte) (replaced bool, err error) {
	return writeDurableAs(root, rel, data, 0o600)
}

// writeDurableAs is writeDurable for a file of another mode.
func writeDurableAs(root *os.Root, rel string, data []byte, mode os.FileMode) (replaced bool, err error) {
	dir := path.Dir(rel)
	if err := makeDir(root, dir); err != nil {
		return false, err
	}
	tmp := rel + ".tmp-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return false, err
	}
	_, err = f.Write(data)
	if err == nil {
		err = fsync(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = giveParentsOwner(root, tmp)
	}
	if err == nil {
		err = retry(func() error { return root.Rename(tmp, rel) })
	}
	if err != nil {
		root.Remove(tmp)
		return false, err
	}
	return true, syncDir(root, dir)
}

// makeDir makes the folder rel, which is below cluster/node, and those between
// the two; without cluster/node it fails. Each is synced into the folder it is
// in, or a power loss could take it with all it holds. That goes for one that
// is there already, too: whoever made it may not have done so.
func makeDir(root *os.Root, rel string) error {
	parent := nodeDir
	for seg := range strings.SplitSeq(strings.TrimPrefix(rel, nodeDir+"/"), "/") {
		dir := path.Join(parent, seg)
		err := root.Mkdir(dir, 0o700)
		if err == nil {
			err = giveParentsOwner(root, dir)
		} else if errors.Is(err, fs.ErrExist) {
			err = nil
		}
		if err == nil {
			err = syncDir(root, parent)
		}
		if err != nil {
			return err
		}
		parent = dir
	}
	return nil
}

// remove removes the file rel durably; one that is not there is no error. The
// folder is synced in that case, too: an earlier try may have removed the file
// and failed to sync, and then a power loss could bring it back.
func remove(root *os.Root, rel string) error {
	if _, err := present(root, rel, func() error { return root.Remove(rel) }); err != nil {
		return err
	}
	if err := syncDir(root, path.Dir(rel)); !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// syncDir syncs a folder so that the names in it survive a power loss; best
// effort where the platform or the filesystem cannot (Windows, EINVAL,
// ENOTSUP).
func syncDir(root *os.Root, rel string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	d, err := root.Open(rel)
	if err != nil {
		return err
	}
	err = fsync(d)
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	return err
}
