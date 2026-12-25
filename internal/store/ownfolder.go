package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// contentClosed is ErrUnreadable for a site's own content folder, files/ or
// the viewer's files/_raw. Nobody can delete or replace that one, so no
// answer may say so (OwnFolder).
type contentClosed struct{ error }

func (e contentClosed) Unwrap() error { return e.error }

// OwnFolder reports whether an ErrUnreadable is about the site's own content
// folder, not one in it. ReopenContent opens it again, if it may.
func OwnFolder(err error) bool { return errors.As(err, new(contentClosed)) }

// openReadable opens dir, a site's content folder, as an os.Root. One that
// cannot be read or searched is ErrUnreadable (OwnFolder).
func openReadable(dir string) (*os.Root, error) {
	r, err := os.OpenRoot(dir) // needs read
	if err == nil {
		if _, err = r.Lstat("."); err == nil { // needs search
			return r, nil
		}
		r.Close()
	}
	if errors.Is(err, fs.ErrPermission) {
		err = contentClosed{unreadable(".")}
	}
	return nil, err
}

// ReopenContent gives Sitebin back what it needs of a site's own content
// folders, files/ and the viewer's files/_raw: read, write and search. They
// are Sitebin's, made with 0755, and no way to change a site closes them; an
// earlier version let an FTP client do it. Without them a site is neither
// served nor changed nor backed up, a locked one no more than any other. It
// reports whether it changed one.
//
// A folder without search showed visitors nothing. Its owner may have meant
// that, and nothing on the disk tells, so the site is Closed to visitors from
// then on: what they get stays as it was until the owner opens it.
func (s *Store) ReopenContent(site *Site) (opened bool, err error) {
	o, err := s.begin()
	if err != nil {
		return false, err
	}
	defer o.done()
	l := o.lockSiteIfChanged(site.ViewID)
	l.Lock()
	defer l.Unlock()
	root, err := os.OpenRoot(site.dir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			err = ErrNotFound
		}
		return false, err
	}
	defer root.Close()
	// files/ first: what is in it cannot be seen before.
	for _, name := range []string{"files", filepath.Join("files", rawDirName)} {
		fi, err := root.Lstat(name)
		if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o700 == 0o700 {
			continue
		}
		was := fi.Mode().Perm()
		meta, err := readMeta(site.dir)
		if errors.Is(err, fs.ErrNotExist) {
			return false, ErrNotFound
		} else if err != nil {
			return false, err
		}
		if meta.Deleting() {
			return false, nil // what removes it opens what it needs
		}
		err = o.change(func() error {
			// As it is, to see that its permissions are Sitebin's to set
			// before anything is noted.
			if err := root.Chmod(name, was); err != nil {
				return err
			}
			if was&0o100 == 0 && meta.Closed == nil {
				now := time.Now().UTC()
				meta.Closed = &now
				if err := writeMeta(site.dir, meta); err != nil {
					return err
				}
				site.Meta = meta
			}
			return root.Chmod(name, 0o755)
		})
		if errors.Is(err, fs.ErrPermission) {
			err = contentClosed{unreadable(".")}
		}
		if err != nil {
			return opened, err
		}
		opened = true
	}
	return opened, nil
}
