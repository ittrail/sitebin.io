//go:build ee

package certstore

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
)

// The protocol's prefixes, its lock lease and its largest value.
const (
	LocalPrefix   = "/internal/storage"   // the node's own Caddy, on the internal listener (the core's storagePath)
	ClusterPrefix = "/cluster/v1/storage" // the followers' relays, on the writer's cluster listener
	LockLease     = 10 * time.Second
	maxValue      = 4 << 20
)

// caPrefix holds Caddy's local CAs: its pki app keeps each one's root and
// intermediate, certificate and key, below pki/authorities/<id>/.
const caPrefix = "pki/authorities/"

// caRoot reports whether key is a local CA's root, pki/authorities/<id>/
// root.crt or root.key: the files a store over the cluster link never
// replaces (a delete over it removes them as any file; Caddy never sends
// one). The root is what every certificate of the CA chains to, so one
// node's replacement would cut every other node's chain. The intermediate
// is not one of them: Caddy renews it on every node, and a node whose
// renewal could not be stored would keep signing with its old one until
// that expired. Any node may replace it, because Caddy reads the root from
// storage again for every renewal: a renewed intermediate chains to the
// stored root, whatever root the node holds in memory.
func caRoot(key string) bool {
	rest, ok := strings.CutPrefix(key, caPrefix)
	if !ok {
		return false
	}
	id, file, ok := strings.Cut(rest, "/")
	return ok && id != "" && (file == "root.crt" || file == "root.key")
}

// WriterOptions configure a Writer.
type WriterOptions struct {
	Dir    string           // <data>/caddy, made when missing, opened as an os.Root: nothing outside is ever touched
	Mark   func(key string) // the writer's journal: units.CaddyName(key), fast
	Now    func() time.Time
	Logger *slog.Logger
	// Fence, when set, is asked under the writer's lock right before a
	// store or a delete touches the disk: false (this node is no longer
	// the writer of the moment) refuses it with 409 NOT_WRITER, and nothing
	// is written, removed or marked.
	Fence func() bool
}

// Writer is the writer's side of Caddy's storage: its disk below Dir, its
// journal hook and its lock leases. Its Handler answers the protocol.
type Writer struct {
	o WriterOptions
	// mu serialises stores and deletes, so a delete never races a store
	// into the tree it removes. Loads and stats take no lock: a store
	// renames a whole file into place.
	mu    sync.Mutex
	locks *leases
	// waitHook, for this package's tests only, runs when a store or a
	// delete is about to take mu. Set before the Writer serves.
	waitHook func()

	// The followers' folder deletes kept because the folder was not empty
	// here: counted since the last log line, under keptMu.
	keptMu     sync.Mutex
	kept       int
	keptLogged time.Time
}

var (
	// errAbsent: a folder on the way to the key is missing.
	errAbsent = errors.New("certstore: a folder on the way to the key is missing")
	// errNotAFolder: something on the way to the key is no real folder (a
	// file, a link).
	errNotAFolder = errors.New("certstore: something on the way to the key is no real folder")
	// errNoValue: the key holds no value (missing, a folder, a link, or no
	// regular file).
	errNoValue = errors.New("certstore: no value at the key")
	// errFenced: the Fence said this node is no longer the writer.
	errFenced = errors.New("certstore: this node is no longer the writer")
	// errExists: a store that may not replace a key found it held.
	errExists = errors.New("certstore: the key is held and may not be replaced")
)

// lockDisk takes mu for a store or a delete and asks the Fence under it. On
// errFenced, mu is not held.
func (w *Writer) lockDisk() error {
	if w.waitHook != nil {
		w.waitHook()
	}
	w.mu.Lock()
	if w.o.Fence != nil && !w.o.Fence() {
		w.mu.Unlock()
		return errFenced
	}
	return nil
}

// Quiesce waits for the store or delete that holds the writer's lock, its
// mark included: it takes the lock and releases it. A switchover's freeze
// calls it once the Fence says no, so a key stored after it is
// refused, and none marked before it lands after the journal's seal.
func (w *Writer) Quiesce() {
	w.mu.Lock()
	w.mu.Unlock() // empty on purpose: the lock is taken only to wait for its holder
}

// NewWriter makes Dir when it is missing (0755, as the core makes it) and
// returns its writer.
func NewWriter(o WriterOptions) (*Writer, error) {
	if o.Dir == "" {
		return nil, errors.New("certstore: no folder")
	}
	if o.Mark == nil {
		return nil, errors.New("certstore: no journal hook")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if err := os.MkdirAll(o.Dir, 0o755); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(o.Dir)
	if err != nil {
		return nil, err
	}
	r.Close()
	return &Writer{o: o, locks: newLeases(o.Now)}, nil
}

// root opens Dir for one operation: every path of it goes through the
// root, so nothing outside Dir is ever touched.
func (w *Writer) root() (*os.Root, error) { return os.OpenRoot(w.o.Dir) }

// native is a slash path below the root as the platform spells it.
func native(rel string) string { return filepath.FromSlash(rel) }

// tempName is a fresh temp in dir ("." for the root's own): a sibling of
// the key it is renamed onto, of fixed length, the shape
// units.IsTemp knows, so replication never ships one.
func tempName(dir string) string {
	b := make([]byte, 8)
	rand.Read(b) // never fails (crypto/rand)
	name := units.CaddyTempPrefix + hex.EncodeToString(b)
	if dir == "." {
		return name
	}
	return dir + "/" + name
}

// folders checks every folder on the way to key, from the top: each must be
// a real folder. A missing one is errAbsent, unless create is set, which
// makes it 0700 (and syncs the folder it was made in); anything else in the
// way is errNotAFolder. A link is never followed: Lstat of a path whose
// every folder was found real.
func folders(r *os.Root, key string, create bool) error {
	segs := strings.Split(key, "/")
	for i := 1; i < len(segs); i++ {
		p := strings.Join(segs[:i], "/")
		fi, err := r.Lstat(native(p))
		if errors.Is(err, fs.ErrNotExist) {
			if !create {
				return errAbsent
			}
			if err := r.Mkdir(native(p), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
				return err
			}
			if err := syncDir(r, path.Dir(p)); err != nil {
				return err
			}
			fi, err = r.Lstat(native(p))
		}
		if err != nil {
			return err
		}
		if !fi.IsDir() {
			return errNotAFolder
		}
	}
	return nil
}

// store writes value at key: a temp sibling, written and synced, renamed
// onto the key (replacing a file or a link there, never writing through
// one), the folder synced, then the key marked. A store that failed before
// the rename leaves no file, its temp included, and marks nothing; the
// folders it made stay, as FileStorage's MkdirAll leaves them.
//
// With noReplace, a key that holds anything here already (a file, a folder,
// a link) is errExists, and nothing is written, made or marked. That is
// decided in the same turn as the write, so of two such stores of a missing
// key the second finds the first's.
func (w *Writer) store(key string, value []byte, noReplace bool) error {
	if err := w.lockDisk(); err != nil {
		return err
	}
	defer w.mu.Unlock()
	r, err := w.root()
	if err != nil {
		return err
	}
	defer r.Close()
	if noReplace {
		switch held, err := occupied(r, key); {
		case err != nil:
			return err
		case held:
			return errExists
		}
	}
	if err := folders(r, key, true); err != nil {
		return err
	}
	dir := path.Dir(key)
	tmp := tempName(dir)
	f, err := r.OpenFile(native(tmp), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(value)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = r.Rename(native(tmp), native(key))
	}
	if err != nil {
		r.Remove(native(tmp))
		return err
	}
	// The key changed on disk: it is marked whatever the folder's sync
	// says.
	err = syncDir(r, dir)
	w.o.Mark(key)
	return err
}

// occupied reports whether anything is at key below real folders: a file, a
// folder or a link, which is never followed. A missing folder on the way is
// nothing there; something on the way that is no real folder is
// errNotAFolder, as a store meets it.
func occupied(r *os.Root, key string) (bool, error) {
	switch err := folders(r, key, false); {
	case errors.Is(err, errAbsent):
		return false, nil
	case err != nil:
		return false, err
	}
	_, err := r.Lstat(native(key))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

// open opens the regular file at key for reading. Anything that is not one,
// below real folders, is errNoValue: a missing key, a folder, a link.
func (w *Writer) open(key string) (*os.File, fs.FileInfo, error) {
	r, err := w.root()
	if err != nil {
		return nil, nil, err
	}
	defer r.Close()
	if err := folders(r, key, false); err != nil {
		if errors.Is(err, errAbsent) || errors.Is(err, errNotAFolder) {
			return nil, nil, errNoValue
		}
		return nil, nil, err
	}
	fi, err := r.Lstat(native(key))
	if errors.Is(err, fs.ErrNotExist) || err == nil && !fi.Mode().IsRegular() {
		return nil, nil, errNoValue
	}
	if err != nil {
		return nil, nil, err
	}
	f, err := r.Open(native(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, errNoValue
	}
	if err != nil {
		return nil, nil, err
	}
	// A store may have renamed another file into place since the Lstat:
	// that one is the value, as long as it is a regular file.
	fi, err = f.Stat()
	if err == nil && !fi.Mode().IsRegular() {
		err = errNoValue
	}
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

// stat is what is at key: a regular file or a real folder, below real
// folders; anything else is errNoValue.
func (w *Writer) stat(key string) (fs.FileInfo, error) {
	r, err := w.root()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if err := folders(r, key, false); err != nil {
		if errors.Is(err, errAbsent) || errors.Is(err, errNotAFolder) {
			return nil, errNoValue
		}
		return nil, err
	}
	fi, err := r.Lstat(native(key))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, errNoValue
	}
	if err != nil {
		return nil, err
	}
	if !fi.Mode().IsRegular() && !fi.IsDir() {
		return nil, errNoValue
	}
	return fi, nil
}

// delete removes key's whole tree, as os.RemoveAll does, and marks the unit
// of every regular file it removed. A missing key, or one below a missing
// folder, is nothing to do. One below something that is no real folder (a
// link) is an error: it is never removed through the link. The folder that
// holds key stays, emptied or not.
//
// Without tree (a follower's delete, over the cluster link)
// a key that is a real folder is removed only when it holds nothing at all
// here: a follower decides from its own copy, which may be stale, and never
// removes the writer's files. A folder that holds anything, a temp
// included, is kept (kept true) and nothing is removed. Emptiness is
// decided under mu, from the folder itself, never through a link.
func (w *Writer) delete(key string, tree bool) (kept bool, err error) {
	if err := w.lockDisk(); err != nil {
		return false, err
	}
	defer w.mu.Unlock()
	r, err := w.root()
	if err != nil {
		return false, err
	}
	defer r.Close()
	switch err := folders(r, key, false); {
	case errors.Is(err, errAbsent):
		return false, nil
	case err != nil:
		return false, err
	}
	if !tree {
		switch empty, err := emptyFolder(r, key); {
		case err != nil:
			return false, err
		case !empty:
			return true, nil
		}
	}
	removed, err := w.removeTree(r, key)
	if removed {
		if serr := syncDir(r, path.Dir(key)); err == nil {
			err = serr
		}
	}
	return false, err
}

// emptyFolder reports false when rel is a real folder holding any entry; a
// missing rel, a file and a link are true (not a folder of the writer's to
// keep). The Lstat never follows a link.
func emptyFolder(r *os.Root, rel string) (bool, error) {
	fi, err := r.Lstat(native(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if !fi.IsDir() {
		return true, nil
	}
	d, err := r.Open(native(rel))
	if err != nil {
		return false, err
	}
	defer d.Close()
	names, err := d.Readdirnames(1)
	if errors.Is(err, io.EOF) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return len(names) == 0, nil
}

// removeTree removes rel and, when it is a real folder, everything below
// it, bottom-up, without following a link: a link is removed as a link. It
// marks each regular file it removed whose path is a key (never a temp's,
// never a folder's), at once, so a failure part-way still journals what
// went. removed reports whether anything was.
func (w *Writer) removeTree(r *os.Root, rel string) (removed bool, err error) {
	fi, err := r.Lstat(native(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if fi.IsDir() {
		d, err := r.Open(native(rel))
		if err != nil {
			return false, err
		}
		names, err := d.Readdirnames(-1)
		d.Close()
		if err != nil {
			return false, err
		}
		sort.Strings(names)
		for _, name := range names {
			gone, err := w.removeTree(r, rel+"/"+name)
			removed = removed || gone
			if err != nil {
				return removed, err
			}
		}
	}
	if err := r.Remove(native(rel)); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return removed, nil
		}
		return removed, err
	}
	if fi.Mode().IsRegular() && units.ValidCaddyKey(rel) {
		w.o.Mark(rel)
	}
	return true, nil
}

// syncDir makes the entries of the folder rel durable. Windows cannot sync
// a folder, and some file systems refuse it: neither is a failure.
func syncDir(r *os.Root, rel string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	f, err := r.Open(native(rel))
	if err != nil {
		return err
	}
	err = f.Sync()
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	return err
}

// cause is what of a disk error may be logged: its operations and the
// cause they end in, never a path, which names a key. os.Root nests one
// *fs.PathError in another (each with a path), so every level is unwrapped;
// what is left is printed only when it wraps nothing more (an errno, "path
// escapes from parent", this package's own).
func cause(err error) string {
	var ops []string
	for {
		var pe *fs.PathError
		var le *os.LinkError
		if errors.As(err, &pe) {
			ops, err = append(ops, pe.Op), pe.Err
		} else if errors.As(err, &le) {
			ops, err = append(ops, le.Op), le.Err
		} else {
			break
		}
	}
	what := "an error that names no cause"
	if err != nil && errors.Unwrap(err) == nil {
		what = err.Error()
	}
	if len(ops) == 0 {
		return what
	}
	return strings.Join(ops, ": ") + ": " + what
}
