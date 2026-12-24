package store

import (
	"archive/zip"
	"bytes"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// ExtractZip unpacks an uploaded zip archive into the site's content root,
// applying the same path sanitation and quota rules as direct uploads.
// Symlink entries are rejected outright and byte budgets are enforced on the
// actual decompressed stream (zip headers are not trusted).
//
// The archive is bounded BEFORE anything is written — more entries than the
// file cap, or a name twice, is refused outright — and the byte and file
// budgets are kept in a running counter across entries rather than re-walking
// the site for each one. An earlier version walked the whole site per entry
// and bounded each entry by the remaining budget alone, so a 1 MB archive of
// 5,000 entries decompressing to 100 MB each cost 5,000 directory walks and
// 500 GB of zeros, all inside the site lock.
func (s *Store) ExtractZip(site *Site, r io.ReaderAt, size int64) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	maxFiles := s.EffMaxFiles(site)
	entries, err := zipEntries(r, size, maxFiles)
	if err != nil {
		return err
	}
	l := o.lockSite(site.ViewID)
	l.Lock()
	defer l.Unlock()
	meta, err := unlockedMeta(site)
	if err != nil {
		return err
	}
	site.Meta = meta // where the content lives, as it is now
	// Files and repository share the byte cap (SiteUsage).
	u, err := s.SiteUsage(site)
	if err != nil {
		return err
	}
	maxBytes, account := s.ByteCap(site)
	root, err := s.openContent(site)
	if err != nil {
		return err
	}
	defer root.Close()
	used, _, err := extractEntries(root, entries, u.Bytes(), u.Files, maxBytes, maxFiles, liveGuard{o: &o, s: s, site: site})
	s.acct.note(site, used, true) // what is in place, a refused archive's first entries too
	if err != nil {
		return refusal(err, account)
	}
	return s.renewExpiryLocked(&o, site)
}

const (
	// maxArchiveEntries is the most entries, folders included, an archive
	// may list, whatever the site's file cap (a container site has none).
	maxArchiveEntries = 200_000
	// maxArchiveDir is the most bytes those entries may take: their names,
	// extra fields and comments.
	maxArchiveDir = 64 << 20
)

// dirReader is an archive as zip.NewReader reads it: it counts the entries of
// the directory in the bytes as they pass, and stops the reading past limit.
// The number the archive states of itself is nothing to go by.
type dirReader struct {
	r     io.ReaderAt
	limit int
	read  bool // the directory has been read: what follows is content

	// The directory is one sequential read. next is where it goes on, size
	// and entries what it has shown so far, tail its last bytes, where a
	// signature may begin.
	next    int64
	size    int64
	entries int
	tail    []byte
}

var dirEntrySignature = []byte("PK\x01\x02")

func (d *dirReader) ReadAt(p []byte, off int64) (int, error) {
	n, err := d.r.ReadAt(p, off)
	if d.read {
		return n, err
	}
	if off != d.next {
		d.size, d.entries, d.tail = 0, 0, nil
	}
	const over = 3 // one less than a signature
	seam := append(d.tail, p[:min(n, over)]...)
	d.entries += bytes.Count(seam, dirEntrySignature) + bytes.Count(p[:n], dirEntrySignature)
	if n >= over {
		seam = p[n-over : n]
	}
	d.tail = bytes.Clone(seam[max(0, len(seam)-over):])
	d.next = off + int64(n)
	if d.size += int64(n); d.size > maxArchiveDir || d.entries > d.limit {
		return 0, fmt.Errorf("%w: the archive lists more than %d entries, folders included; send it in parts", ErrTooManyFiles, d.limit)
	}
	return n, err
}

type zipEntry struct {
	f   *zip.File
	rel string
}

// zipEntries opens an archive and bounds it before anything is written: a
// symlink, a bad path, a name twice or more entries than maxFiles is refused.
//
// The archive's directory is bounded while it is read (dirReader): one entry
// takes many times its bytes in memory, and a folder's counts like any.
func zipEntries(r io.ReaderAt, size int64, maxFiles int) ([]zipEntry, error) {
	d := &dirReader{r: r, limit: maxArchiveEntries}
	if maxFiles < maxArchiveEntries/2 {
		d.limit = min(maxArchiveEntries, 2*maxFiles+1000) // room for the folders
	}
	zr, err := zip.NewReader(d, size)
	d.read = true
	if err != nil {
		if damagedEntry(err) {
			return nil, fmt.Errorf("%w: %v", ErrBadArchive, err)
		}
		if errors.Is(err, ErrTooManyFiles) {
			return nil, err
		}
		return nil, fmt.Errorf("read zip: %w", err) // the spool, not the upload
	}
	entries := make([]zipEntry, 0, len(zr.File))
	seen := make(map[string]bool, len(zr.File))
	for _, f := range zr.File {
		name := strings.ReplaceAll(f.Name, `\`, "/") // tolerate Windows-built zips
		if strings.HasSuffix(name, "/") {
			continue // directories materialize via file writes
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("%w: zip entry %q is a symlink", ErrBadPath, f.Name)
		}
		rel, err := CleanRelPath(name)
		if err == nil {
			err = CheckFileDepth(rel) // before anything is written
		}
		if err != nil {
			return nil, fmt.Errorf("zip entry %q: %w", f.Name, err)
		}
		if seen[rel] {
			return nil, fmt.Errorf("%w: zip entry %q appears twice", ErrBadPath, f.Name)
		}
		seen[rel] = true
		entries = append(entries, zipEntry{f: f, rel: rel})
	}
	if len(entries) > maxFiles {
		return nil, fmt.Errorf("%w: the archive holds %d files, the site allows %d", ErrTooManyFiles, len(entries), maxFiles)
	}
	return entries, nil
}

// extractEntries writes validated entries into root, keeping the byte and
// file budgets in a running counter rather than re-walking the tree per
// entry. It returns the updated totals. Each entry passes g like any file
// (see writeFileIn); a hold stops the extraction.
func extractEntries(root *os.Root, entries []zipEntry, used int64, count int, maxBytes int64, maxFiles int, g fileGuard) (int64, int, error) {
	for _, e := range entries {
		rc, err := e.f.Open()
		if err != nil {
			if damagedEntry(err) {
				return used, count, fmt.Errorf("%w: zip entry %q: %v", ErrBadArchive, e.f.Name, err)
			}
			return used, count, fmt.Errorf("zip entry %q: %w", e.f.Name, err)
		}
		written, existing, err := writeFileIn(root, e.rel, rc, used, count, maxBytes, maxFiles, g)
		rc.Close()
		if err != nil {
			if damagedEntry(err) {
				return used, count, fmt.Errorf("%w: zip entry %q: %v", ErrBadArchive, e.f.Name, err)
			}
			return used, count, fmt.Errorf("zip entry %q: %w", e.f.Name, err)
		}
		used += written - existing
		if existing == 0 {
			count++
		}
	}
	return used, count, nil
}

// damagedEntry reports whether reading an archive or an entry failed because
// the archive is damaged — not a zip, a checksum mismatch, a corrupt deflate
// stream, data cut short — rather than because of the site's caps or a read
// error on the server's own spool file, which stays an internal error (and
// whose message, naming a server path, is never shown to the uploader).
func damagedEntry(err error) bool {
	var corrupt flate.CorruptInputError
	return errors.Is(err, zip.ErrChecksum) || errors.Is(err, zip.ErrFormat) ||
		errors.Is(err, zip.ErrAlgorithm) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, io.EOF) || errors.As(err, &corrupt)
}
