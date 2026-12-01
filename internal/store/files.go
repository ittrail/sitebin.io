package store

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/ittrail/sitebin.io/internal/abuse"
	"github.com/ittrail/sitebin.io/internal/zipstream"
)

// FileInfo describes one stored user file.
type FileInfo struct {
	Path string `json:"path"` // slash-separated, relative to the content root
	Size int64  `json:"size"`
}

// reservedTopLevel are names uploads may not use at the content root:
// _sitebin is the backend route prefix on site origins, _raw holds viewer-mode
// originals, and meta.json is guarded against confusion even though it lives
// one level above files/.
var reservedTopLevel = map[string]bool{"_sitebin": true, rawDirName: true, "meta.json": true}

// CleanRelPath validates and normalizes an upload path. It returns a
// slash-separated relative path that cannot escape the content root.
func CleanRelPath(p string) (string, error) {
	if p == "" || len(p) > 1024 {
		return "", ErrBadPath
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return "", ErrBadPath
		}
	}
	if strings.Contains(p, `\`) || strings.HasPrefix(p, "/") {
		return "", ErrBadPath
	}
	if len(p) >= 2 && p[1] == ':' {
		return "", ErrBadPath
	}
	c := path.Clean(p)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") || strings.HasPrefix(c, "/") {
		return "", ErrBadPath
	}
	segs := strings.Split(c, "/")
	first := strings.ToLower(segs[0])
	if reservedTopLevel[first] || strings.HasPrefix(first, ".sitebin-") {
		return "", ErrBadPath
	}
	for _, seg := range segs {
		if seg == "" || len(seg) > 255 {
			return "", ErrBadPath
		}
	}
	return c, nil
}

// HumanBytes renders a byte count for people: "512 B", "3.4 MB", "120 GB".
// The one copy the CLI and the dashboard share.
func HumanBytes(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	const units = "KMGT"
	f := float64(n)
	i := -1
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	if f >= 100 {
		return fmt.Sprintf("%.0f %cB", f, units[i])
	}
	return fmt.Sprintf("%.1f %cB", f, units[i])
}

// OpenServedRoot opens the folder the file server serves — files/, which in
// viewer mode holds the generated wrapper beside _raw/ — as an os.Root. Unlike
// OpenContentRoot it never creates the folder: it is for a reader that may run
// after the site was deleted (authz's cache and analytics page checks), which
// must not bring the folder back. The caller closes it.
func OpenServedRoot(site *Site) (*os.Root, error) { return os.OpenRoot(site.FilesDir()) }

// usage returns the current byte and file count under dir (0s if missing).
// Only regular files count: a symlink or a socket a container left behind is
// not content anyone uploaded, and nothing Sitebin serves.
func usage(dir string) (bytes int64, files int, err error) {
	err = filepath.WalkDir(dir, func(_ string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		// Sitebin's own markers are not the user's files and must not eat into
		// the quota they paid for: a 200-file tier would otherwise allow 199.
		if d.Name() == SPAMarker || d.Name() == TrustedMarker {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		bytes += fi.Size()
		files++
		return nil
	})
	if os.IsNotExist(err) {
		return 0, 0, nil
	}
	return bytes, files, err
}

// Usage reports the site's current content size and file count.
func (s *Store) Usage(site *Site) (int64, int, error) {
	return usage(site.ContentDir())
}

// EffMaxBytes returns the site's effective storage cap: its stamped per-site
// quota (from the owner's tier) if set, else the instance global.
func (s *Store) EffMaxBytes(site *Site) int64 {
	if site.Meta.QuotaBytes > 0 {
		return site.Meta.QuotaBytes
	}
	return s.maxSiteBytes
}

// EffMaxFiles returns the site's effective file-count cap. A container site
// has none: installing a project's dependencies writes tens of thousands of
// files, and the byte cap already bounds what the count would protect.
func (s *Store) EffMaxFiles(site *Site) int {
	if site.Meta.Mode == ModeContainer {
		return math.MaxInt
	}
	if site.Meta.QuotaFiles > 0 {
		return site.Meta.QuotaFiles
	}
	return s.maxFiles
}

// SaveFile stores one file at relPath inside the site's content root,
// enforcing the per-site byte and file-count limits.
func (s *Store) SaveFile(site *Site, relPath string, r io.Reader) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	rel, err := CleanRelPath(relPath)
	if err != nil {
		return err
	}
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	return s.saveFileLocked(&o, site, rel, r)
}

func (s *Store) saveFileLocked(o *op, site *Site, rel string, r io.Reader) error {
	// The gate let the request in before it took the site lock; a hold (or
	// the operator's lock) placed since then — by a parallel upload, say —
	// freezes the content this write would change.
	if err := s.CheckUnlocked(site); err != nil {
		return err
	}
	// Files and repository share the byte cap (SiteUsage); the owner's
	// account cap may leave less (ByteCap).
	u, err := s.SiteUsage(site)
	if err != nil {
		return err
	}
	maxBytes, account := s.ByteCap(site)
	written, existing, err := s.writeFileLocked(o, site, rel, r, u.Bytes(), u.Files, maxBytes, s.EffMaxFiles(site))
	if err != nil {
		return refusal(err, account)
	}
	s.acct.note(site, u.Bytes()-existing+written)
	return s.renewExpiryLocked(o, site)
}

// writeFileLocked writes one file into the site's content root against a
// budget the CALLER has measured; see writeFileIn. The caller holds the site
// lock, which is what lets the abuse guard settle its verdict in meta.json
// before the file is renamed into place.
func (s *Store) writeFileLocked(o *op, site *Site, rel string, r io.Reader, used int64, count int, maxBytes int64, maxFiles int) (written, existing int64, err error) {
	root, err := s.openContent(site)
	if err != nil {
		return 0, 0, err
	}
	defer root.Close()
	return writeFileIn(root, rel, r, used, count, maxBytes, maxFiles, liveGuard{o: o, s: s, site: site})
}

// fileGuard sees one file between being written and becoming visible: it
// scans the bytes as they stream to the temp file, and settles the verdict
// before the rename. See guard.go.
type fileGuard interface {
	// scan returns the scan for the file at rel, or nil when it is not
	// scanned.
	scan(rel string) *abuse.Scan
	// settle acts on a finished scan. ErrHeld means the site is now locked:
	// the file is still put in place, as evidence, and the write fails.
	// Any other error discards the file.
	settle(res abuse.Result) error
	// commit runs the verdict and the rename that makes the file visible:
	// on a live site as one change of the write barrier, which a freeze
	// refuses (barrier.go); in a replacement's node-local staging folder
	// as it is.
	commit(fn func() error) error
	// cut is asked after each chunk of the file is read and before it is
	// written: an error stops the write, which then removes its temp file. A
	// live site's write is cut once the freeze has begun (barrier.go's
	// cutAtFreeze).
	cut() error
}

// cutReader is the file's source as writeFileIn reads it: io.LimitReader's
// limit, plus the guard's cut after each chunk, so a chunk that arrives
// after the freeze is never written. It takes the place of the
// LimitedReader, so the cut costs a write no allocation of its own.
type cutReader struct {
	r io.Reader
	n int64 // bytes left to read
	g fileGuard
}

func (c *cutReader) Read(p []byte) (int, error) {
	if c.n <= 0 {
		return 0, io.EOF
	}
	if int64(len(p)) > c.n {
		p = p[:c.n]
	}
	n, err := c.r.Read(p)
	c.n -= int64(n)
	if cerr := c.g.cut(); cerr != nil {
		return 0, cerr
	}
	return n, err
}

// writeFileIn writes one file into root against a budget the CALLER has
// measured: used and count are the totals already in root, maxBytes and
// maxFiles the site's caps. It returns the bytes written and the size of the
// file it replaced (0 for a new one), so a caller writing many files can keep
// the totals current without walking the tree again. root is the live content
// root or a replacement's staging root; the rules are the same for both.
//
// g scans the file as it is written and settles the verdict after the last
// byte and before the rename, so nothing it holds is ever visible under its
// real name. The verdict and the rename are g's commit; a refused commit
// removes the temp file and changes nothing.
func writeFileIn(root *os.Root, rel string, r io.Reader, used int64, count int, maxBytes int64, maxFiles int, g fileGuard) (written, existing int64, err error) {
	dst := filepath.FromSlash(rel)
	if fi, err := root.Lstat(dst); err == nil {
		if fi.IsDir() {
			return 0, 0, ErrBadPath
		}
		existing = fi.Size()
	} else if !os.IsNotExist(err) {
		// Anything but "not there" — above all a parent that is a link out of
		// the site — is a path this site may not write.
		return 0, 0, ErrBadPath
	} else if count+1 > maxFiles {
		return 0, 0, ErrTooManyFiles
	}
	budget := maxBytes - (used - existing)
	if budget < 0 {
		return 0, existing, ErrTooLarge
	}
	if dir := filepath.Dir(dst); dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return 0, existing, fmt.Errorf("create dirs: %w", err)
		}
	}
	tmp := dst + ".sbtmp"
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return 0, existing, fmt.Errorf("create file: %w", err)
	}
	sc := g.scan(rel)
	var w io.Writer = f
	if sc != nil {
		w = io.MultiWriter(f, sc)
	}
	written, err = io.Copy(w, &cutReader{r: r, n: budget + 1, g: g})
	if err == nil && written > budget {
		// The reader stops silently at budget+1: past the budget by one is
		// past the budget.
		err = ErrTooLarge
	}
	if cerr := f.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		root.Remove(tmp)
		return 0, existing, err
	}
	var held error
	err = g.commit(func() error {
		if sc != nil {
			if err := g.settle(sc.Result()); err != nil {
				if !errors.Is(err, ErrHeld) {
					return err
				}
				held = err
			}
		}
		if err := root.Rename(tmp, dst); err != nil {
			return fmt.Errorf("commit file: %w", err)
		}
		return nil
	})
	if err != nil {
		root.Remove(tmp)
		return 0, existing, err
	}
	return written, existing, held
}

// DeleteFile removes one file and prunes now-empty parent directories.
func (s *Store) DeleteFile(site *Site, relPath string) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	rel, err := CleanRelPath(relPath)
	if err != nil {
		return err
	}
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	if err := s.CheckUnlocked(site); err != nil {
		return err
	}

	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	dst := filepath.FromSlash(rel)
	if fi, err := root.Lstat(dst); err != nil {
		if os.IsNotExist(err) {
			return ErrNotFound
		}
		return ErrBadPath
	} else if fi.IsDir() {
		return ErrBadPath
	}
	if err := o.change(func() error {
		if err := root.Remove(dst); err != nil {
			return err
		}
		for d := filepath.Dir(dst); d != "."; d = filepath.Dir(d) {
			if root.Remove(d) != nil { // fails when non-empty — that's the stop signal
				break
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return s.renewExpiryLocked(&o, site)
}

// ClearFiles wipes the site's content root.
func (s *Store) ClearFiles(site *Site) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	if err := o.change(func() error { return clearContentDir(site.ContentDir()) }); err != nil {
		return err
	}
	return s.renewExpiryLocked(&o, site)
}

// clearContentDir empties a content root. The caller holds the site lock.
func clearContentDir(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		// Sitebin's own markers survive a replace. They are not the caller's
		// files, and dropping them would silently change how the site is served
		// — a replace upload would strip the trust marker and harden the site
		// until the next cleanup sweep put it back, which for a site that
		// deploys on every push means breaking itself on every push.
		if e.Name() == SPAMarker || e.Name() == TrustedMarker {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			return err
		}
	}
	return nil
}

// MaxEditableBytes caps files that can be read for in-browser editing.
const MaxEditableBytes = 2 << 20

// ReadContentFile returns the bytes of a content file (for the in-browser
// editor). Files larger than MaxEditableBytes are refused.
func (s *Store) ReadContentFile(site *Site, relPath string) ([]byte, error) {
	rel, err := CleanRelPath(relPath)
	if err != nil {
		return nil, err
	}
	root, err := s.openContent(site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	p := filepath.FromSlash(rel)
	fi, err := root.Lstat(p)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, ErrBadPath
	}
	if !fi.Mode().IsRegular() {
		return nil, ErrBadPath
	}
	if fi.Size() > MaxEditableBytes {
		return nil, ErrTooLarge
	}
	return root.ReadFile(p)
}

// ZipContent writes a zip archive of the site's content files to w as it
// walks them (zipstream: media stored, the rest deflated fast, each file's
// time kept). Nothing is spooled; a client that stops reading stops the walk.
func (s *Store) ZipContent(site *Site, w io.Writer) error {
	dir := site.ContentDir()
	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	zw := zipstream.NewWriter(w)
	walkErr := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		// Regular files only: a symlink is never followed out of the site,
		// and a socket or pipe has no bytes to archive.
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		// Sitebin's own markers (and any top-level ".sitebin-" name, which
		// CleanRelPath refuses) stay out: one of them in the archive failed
		// the whole re-upload of a downloaded ZIP.
		if !strings.ContainsRune(rel, filepath.Separator) && strings.HasPrefix(strings.ToLower(rel), ".sitebin-") {
			return nil
		}
		src, err := root.Open(rel)
		if err != nil {
			return nil // vanished or swapped for something else since the walk saw it
		}
		defer src.Close()
		fi, err := src.Stat()
		if err != nil || !fi.Mode().IsRegular() {
			return nil
		}
		name := filepath.ToSlash(rel)
		zf, err := zw.CreateHeader(&zip.FileHeader{Name: name, Method: zipstream.Method(name), Modified: fi.ModTime()})
		if err != nil {
			return err
		}
		_, err = io.Copy(zf, src)
		return err
	})
	if closeErr := zw.Close(); walkErr == nil {
		return closeErr
	}
	return walkErr
}

// ListFiles returns the site's user files sorted by path.
func (s *Store) ListFiles(site *Site) ([]FileInfo, error) {
	root := site.ContentDir()
	var out []FileInfo
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil // directories, and links or sockets a container left
		}
		if d.Name() == SPAMarker || d.Name() == TrustedMarker {
			return nil // internal marker, not a user file
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		out = append(out, FileInfo{Path: filepath.ToSlash(rel), Size: fi.Size()})
		return nil
	})
	if os.IsNotExist(err) {
		return []FileInfo{}, nil
	}
	if err != nil {
		return nil, err
	}
	if out == nil {
		out = []FileInfo{}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}
