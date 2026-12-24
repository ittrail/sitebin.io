package store

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

// Usage is what a site holds against its byte cap: its files and its Git
// repository, which share the one cap. Files counts content files only —
// the file cap is about what was uploaded, and a pack file is not that.
type Usage struct {
	FileBytes int64
	GitBytes  int64
	Files     int
	Entries   int // everything in files/: files, folders, links and the rest
}

// Bytes is the figure counted against the site's byte cap and reported
// beside it: files and repository together.
func (u Usage) Bytes() int64 { return u.FileBytes + u.GitBytes }

// SiteUsage is the central byte function: every write's cap check counts a
// site's bytes through it (byteChecks in usage_test.go lists them), and so
// does every size report (the edit page, get_site, the dashboard), so none
// can forget the repository. It walks the content directory as
// usage does and the repository (GitDir) the same way — regular files only,
// links neither counted nor followed. A site with no repository has
// GitBytes 0. Every answer is noted for the account storage cap
// (accountusage.go), which is how the figures of sites in use stay current.
//
// Store.Usage stays files-only where the figure is about files, not the
// cap: file COUNTS (WebDAV's new-file check), the MCP download bound (a
// download is of the files), and the container runtime's stop rule
// (enforceStorage, through ext.SiteInfo.Bytes), which must never stop an app
// for a push.
//
// With ErrUnreadable the figures are what could be counted: a report shows
// them, and a write, whose cap nobody can check then, is refused.
func (s *Store) SiteUsage(site *Site) (Usage, error) {
	fb, n, entries, ferr := usage(site.ContentDir())
	if ferr != nil && !errors.Is(ferr, ErrUnreadable) {
		return Usage{}, ferr
	}
	gb, err := repoBytes(site.GitDir())
	if err != nil {
		return Usage{}, err
	}
	u := Usage{FileBytes: fb, GitBytes: gb, Files: n, Entries: entries}
	s.acct.note(site, u.Bytes(), ferr == nil) // the account storage cap's figure
	return u, ferr
}

// CheckCopy refuses a copy of what is at from to to (both native, relative to
// the site's files) that the site has no room for, by its caps and its
// owner's, or that would be nested too deep (CheckMove). What is at to makes
// room, since a copy replaces it. For a caller that removes that first, and
// copies file by file; each file is checked again when it is committed. The
// caller holds the site lock.
//
// folderOnly says that a folder is copied without what is in it.
func (s *Store) CheckCopy(site *Site, from, to string, folderOnly bool) error {
	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	fi, err := root.Lstat(from)
	if err != nil {
		return nil // for the copy to say
	}
	if fi.IsDir() && folderOnly {
		return CheckFolderDepth(to)
	}
	if err := checkMove(root, from, to, true); err != nil {
		return err
	}
	bytes, files, err := below(root, from)
	if err != nil {
		return err
	}
	gone, goneFiles, err := below(root, to)
	if err != nil {
		return err
	}
	u, err := s.SiteUsage(site)
	if err != nil {
		return err
	}
	if u.Files-goneFiles+files > s.EffMaxFiles(site) {
		return ErrTooManyFiles
	}
	if maxBytes, account := s.ByteCap(site); u.Bytes()-gone+bytes > maxBytes {
		return refusal(ErrTooLarge, account)
	}
	return nil
}

// below sums the regular files at rel (native) in root: the file itself, or
// everything in the folder. Nothing there is nothing, and so is what lies
// behind a link, which a commit counts.
func below(root *os.Root, rel string) (bytes int64, files int, err error) {
	start := filepath.ToSlash(rel)
	err = fsx.Walk(root, start, func(_ string, fi fs.FileInfo, _ func() (string, error)) error {
		if fi.Mode().IsRegular() {
			bytes += fi.Size()
			files++
		}
		return nil
	})
	if errors.Is(err, fsx.ErrAbsent) {
		return 0, 0, nil
	}
	if err != nil {
		err = walkedPast(start, err)
	}
	return bytes, files, err
}

// repoBytes sums the regular files under a repository (0 if it is missing).
// A file that vanishes between being listed and being read — gc replacing
// packs, a push moving its temporary pack into place — is skipped rather
// than failing the count, or counting the whole repository as empty.
func repoBytes(dir string) (int64, error) {
	var n int64
	err := filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		n += fi.Size()
		return nil
	})
	return n, err
}
