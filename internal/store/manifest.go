package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"sort"
	"strings"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// Unit manifests: the listing a cluster compares to decide whether a follower
// holds what the writer holds. A manifest is a pure walk of a unit's roots
// below an os.Root of the data dir; it never follows a link, so a link a
// container planted in a site cannot make a manifest list (or a follower
// fetch) anything outside the unit.

// EntryType says what an entry of a manifest is.
type EntryType string

const (
	EntryDir   EntryType = "d"
	EntryFile  EntryType = "f"
	EntryLink  EntryType = "l"
	EntryIndex EntryType = "i"
)

// Entry is one path of a unit.
type Entry struct {
	Path   string    `json:"p"` // slash path below the data dir
	Type   EntryType `json:"t"`
	Size   int64     `json:"s,omitempty"` // files
	Mtime  int64     `json:"m,omitempty"` // files: unix ns
	Mode   uint32    `json:"o"`           // permission bits
	Target string    `json:"l,omitempty"` // EntryLink: the target as read
	Site   string    `json:"i,omitempty"` // EntryIndex: the view id the link names
}

// Manifest lists a unit.
type Manifest struct {
	Unit    string  `json:"unit"`
	Exists  bool    `json:"exists"`  // any of the unit's roots exists
	Entries []Entry `json:"entries"` // sorted by Path
}

// Digest is a SHA-256 over the entries in path order, "sha256:<hex>", or ""
// when no root of the unit exists. The unit's name is not part of it, and a
// directory contributes its mode only, never a time.
func (m Manifest) Digest() string {
	if !m.Exists {
		return ""
	}
	h := sha256.New()
	for _, e := range m.Entries {
		fmt.Fprintf(h, "%s\x00%s\x00%d\x00%d\x00%d\x00%s\x00%s\n", e.Path, e.Type, e.Size, e.Mtime, e.Mode, e.Target, e.Site)
	}
	return "sha256:" + hex.EncodeToString(h.Sum(nil))
}

var indexDirs = []string{"edit-index", "domain-index", "path-index", "address-index"}

// IsIndexPath reports whether rel (slash path below the data dir) is below
// one of the index folders.
func IsIndexPath(rel string) bool {
	for _, d := range indexDirs {
		if strings.HasPrefix(rel, d+"/") && len(rel) > len(d)+1 {
			return true
		}
	}
	return false
}

// cleanSegment reports whether s is one plain path segment.
func cleanSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\\x00")
}

// CoreUnitRoots names the paths (slash, below the data dir) a core unit
// holds. ok is false for any name that is not a core unit, or that is
// malformed: a view id must be valid, an index rel one clean segment below
// its folder (two below path-index).
func CoreUnitRoots(unit string) (roots []string, ok bool) {
	switch unit {
	case UnitZones:
		return []string{"zones"}, true
	case UnitReports:
		return []string{"reports"}, true
	case UnitSalts:
		return []string{"analytics/salts"}, true
	case UnitSecret:
		return []string{".secret"}, true
	case UnitAbuseRules:
		return []string{AbuseRulesFile}, true
	case UnitBackupMark:
		return []string{"backup-last.json"}, true
	}
	if rest, found := strings.CutPrefix(unit, "site/"); found {
		id, kind, _ := strings.Cut(rest, "/")
		if !ids.ValidID(id) {
			return nil, false
		}
		base := sitesDirName + "/" + id
		switch {
		case !strings.Contains(rest, "/"):
			return []string{base + "/meta.json", base + "/files"}, true
		case kind == "stats":
			return []string{base + "/stats.json", base + "/provenance.jsonl", base + "/analytics"}, true
		case kind == "git":
			return []string{base + "/git"}, true
		}
		return nil, false
	}
	if rel, found := strings.CutPrefix(unit, "index/"); found {
		parts := strings.Split(rel, "/")
		want := 2
		if parts[0] == "path-index" {
			want = 3
		}
		if len(parts) != want || !slices.Contains(indexDirs, parts[0]) {
			return nil, false
		}
		for _, p := range parts {
			if !cleanSegment(p) {
				return nil, false
			}
		}
		return []string{rel}, true
	}
	return nil, false
}

// indexSiteOf is the view id an index link's target names: its last element,
// whatever the separator (a Windows junction holds an absolute path).
func indexSiteOf(target string) string {
	return path.Base(strings.ReplaceAll(strings.TrimRight(target, `/\`), `\`, "/"))
}

// linkLike reports modes the walk treats as a link: a symlink, or the
// irregular entry a Windows junction shows up as.
func linkLike(mode fs.FileMode) bool { return mode&(fs.ModeSymlink|fs.ModeIrregular) != 0 }

// WalkUnit lists the roots of a unit below root (the data dir). A root that
// does not exist is simply absent; a root whose parent is not a real
// directory is an error. Links are entries, never followed; skip leaves out
// paths (and what is below them). A path that vanishes mid-walk is left out;
// any other error fails the walk, so a manifest is never shorter than the
// tree. The walk is fsx.Walk: on unix by descriptor, so a FIFO a container
// swapped in for a folder can never block it (and with it the unit's lock).
//
// A manifest is held in memory whole, and a container writes as many paths into
// its site as it likes, so a unit that lists more than MaxManifest is an error
// too: fsx.ErrTooLarge.
func WalkUnit(root *os.Root, unit string, roots []string, skip func(rel string) bool) (Manifest, error) {
	return WalkUnitWithin(root, unit, roots, skip, MaxManifest)
}

// MaxManifest bounds what a unit may list: about the bytes its manifest takes
// as JSON.
const MaxManifest = 256 << 20

// WalkUnitWithin is WalkUnit for a unit that lists no more than max bytes.
func WalkUnitWithin(root *os.Root, unit string, roots []string, skip func(rel string) bool, max int64) (Manifest, error) {
	m := Manifest{Unit: unit, Entries: []Entry{}}
	b := fsx.NewBudget(max)
	for _, r := range roots {
		if err := walkRoot(root, r, skip, b, &m); err != nil {
			return Manifest{}, fmt.Errorf("manifest %s: %w", unit, err)
		}
	}
	sort.Slice(m.Entries, func(i, j int) bool { return m.Entries[i].Path < m.Entries[j].Path })
	return m, nil
}

func walkRoot(root *os.Root, rel string, skip func(string) bool, b *fsx.Budget, m *Manifest) error {
	// Every parent must be a real directory (fsx.Walk: ErrNotDir otherwise):
	// os.Root keeps a link inside the data dir, but a linked parent would
	// still show another unit's files under this one's name. Only a missing
	// root or parent (fsx.ErrAbsent) is an absent root: any other error,
	// fs.ErrNotExist from the middle of a walk included, fails it, because an
	// absent root that was really a walk cut short would be a manifest a
	// follower deletes by.
	err := fsx.WalkWithin(root, rel, b, func(p string, fi fs.FileInfo, readlink func() (string, error)) error {
		m.Exists = true // rel itself is the first visit
		if skip != nil && skip(p) {
			if fi.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		return addEntry(p, fi, readlink, b, m)
	})
	if errors.Is(err, fsx.ErrAbsent) {
		return nil
	}
	return err
}

// addEntry records one path, by its own (Lstat) info.
func addEntry(p string, fi fs.FileInfo, readlink func() (string, error), b *fsx.Budget, m *Manifest) error {
	mode := fi.Mode()
	e := Entry{Path: p, Mode: uint32(mode.Perm())}
	switch {
	case linkLike(mode):
		target, err := readlink()
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			if mode&fs.ModeSymlink == 0 {
				return nil // an irregular entry that is no link: left out
			}
			return err
		}
		if IsIndexPath(p) {
			site := indexSiteOf(target)
			if !ids.ValidID(site) {
				return nil
			}
			e.Type, e.Site = EntryIndex, site
		} else {
			if err := b.Take(len(target)); err != nil {
				return err
			}
			e.Type, e.Target = EntryLink, target
		}
	case mode.IsDir():
		e.Type = EntryDir
	case mode.IsRegular():
		e.Type, e.Size, e.Mtime = EntryFile, fi.Size(), fi.ModTime().UnixNano()
	default:
		return nil // socket, fifo, device
	}
	m.Entries = append(m.Entries, e)
	return nil
}

// ReadUnit runs fn holding the lock that guards a core unit, without marking
// the unit changed: a manifest and the bytes it names are read in one hold.
// ok is false, and fn does not run, for a name that is not a core unit.
// Units without a lock of their own (indexes, salts, secret, the Git
// repository, ...) run fn unlocked: git writes into a repository while it is
// listed, so one listing of it proves nothing (repl's writer compares two).
// fn must not call a store method that takes the same lock.
func (s *Store) ReadUnit(unit string, fn func() error) (ok bool, err error) {
	if _, ok := CoreUnitRoots(unit); !ok {
		return false, nil
	}
	switch {
	case unit == UnitZones:
		s.zones.mu.Lock()
		defer s.zones.mu.Unlock()
	case unit == UnitReports:
		s.reportsMu.Lock()
		defer s.reportsMu.Unlock()
	case strings.HasPrefix(unit, "site/"):
		id, kind, _ := strings.Cut(strings.TrimPrefix(unit, "site/"), "/")
		switch kind {
		case "":
			mu := s.lockSiteQuiet(id)
			mu.Lock()
			defer mu.Unlock()
		case "stats":
			mu := s.lockStatsQuiet(id)
			mu.Lock()
			defer mu.Unlock()
		}
	}
	return true, fn()
}
