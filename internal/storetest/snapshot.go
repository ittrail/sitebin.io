package storetest

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"testing"
)

// Node is one entry of a recorded tree.
type Node struct {
	Type   string // "dir", "file", "link" or "other"
	Size   int64  // files only
	Mtime  int64  // files only, UnixNano
	Mode   uint32 // permission bits
	Target string // links only, as Options.Link renders it
	SHA    string // files only, hex SHA-256
}

// Snapshot maps a slash-separated path relative to the recorded dir to its
// node. The dir itself is not an entry.
type Snapshot map[string]Node

// Options tune Take.
type Options struct {
	Skip func(rel string, isDir bool) bool // leave this path (and below a dir) out
	Link func(rel, target string) string   // a link's comparison form; nil = its target
}

// Take records every entry below dir without following links. A walk error
// fails the test.
func Take(t testing.TB, dir string, o Options) Snapshot {
	t.Helper()
	snap := Snapshot{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		rel = filepath.ToSlash(rel)
		if o.Skip != nil && o.Skip(rel, d.IsDir()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		n := Node{Mode: uint32(info.Mode().Perm())}
		switch {
		case info.Mode()&fs.ModeSymlink != 0:
			n.Type = "link"
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			n.Target = target
			if o.Link != nil {
				n.Target = o.Link(rel, target)
			}
		case info.IsDir():
			n.Type = "dir"
		case info.Mode().IsRegular():
			n.Type = "file"
			n.Size = info.Size()
			n.Mtime = info.ModTime().UnixNano()
			f, err := os.Open(p)
			if err != nil {
				return err
			}
			h := sha256.New()
			_, err = io.Copy(h, f)
			f.Close()
			if err != nil {
				return err
			}
			n.SHA = hex.EncodeToString(h.Sum(nil))
		default:
			n.Type = "other"
		}
		snap[rel] = n
		return nil
	})
	if err != nil {
		t.Fatalf("storetest.Take %s: %v", dir, err)
	}
	return snap
}

// Diff lists how a and b differ, one line per path, sorted. Empty means
// equal. Permission bits are compared on unix only.
func Diff(a, b Snapshot) []string {
	paths := map[string]bool{}
	for p := range a {
		paths[p] = true
	}
	for p := range b {
		paths[p] = true
	}
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)

	var out []string
	for _, p := range sorted {
		x, inA := a[p]
		y, inB := b[p]
		switch {
		case !inB:
			out = append(out, fmt.Sprintf("%s: only in the first (%s)", p, x.Type))
		case !inA:
			out = append(out, fmt.Sprintf("%s: only in the second (%s)", p, y.Type))
		default:
			if x.Type != y.Type {
				out = append(out, fmt.Sprintf("%s: type %s != %s", p, x.Type, y.Type))
				continue
			}
			var what []string
			if x.SHA != y.SHA {
				what = append(what, "content")
			}
			if x.Size != y.Size {
				what = append(what, fmt.Sprintf("size %d != %d", x.Size, y.Size))
			}
			if x.Mtime != y.Mtime {
				what = append(what, fmt.Sprintf("mtime %d != %d", x.Mtime, y.Mtime))
			}
			if x.Target != y.Target {
				what = append(what, fmt.Sprintf("link %q != %q", x.Target, y.Target))
			}
			if runtime.GOOS != "windows" && x.Mode != y.Mode {
				what = append(what, fmt.Sprintf("mode %o != %o", x.Mode, y.Mode))
			}
			if len(what) > 0 {
				out = append(out, fmt.Sprintf("%s: %v", p, what))
			}
		}
	}
	return out
}
