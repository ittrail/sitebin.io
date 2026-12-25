package gitrepo

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

// ErrDamaged means that something a ref of the repository leads to is not
// there: a commit, a folder or a file.
var ErrDamaged = errors.New("gitrepo: the repository is damaged")

// The exit status of git fsck is a sum. fsckMissing says that something a ref
// leads to was not found, fsckObject and fsckRefs that an object or a ref is
// not as it should be. Any other part keeps fsckMissing from being taken for
// proof. From fsckNone on, git gave up.
//
// Objects in a pack whose index is broken are not found either, and whether
// git's status says so depends on its version (2.47 and 2.49 add 64, 2.56
// does not). So the indexes are looked at here, too (checkIndexes).
const (
	fsckObject  = 1
	fsckMissing = 2
	fsckRefs    = 8
	fsckNone    = 128
)

// Check reports whether everything dir's refs lead to is there: nil, or
// ErrDamaged with the first thing git found missing. Any other error means
// that it is not known: git was killed or had no time, does not know the
// repository's format, could not read it, or a pack's index is broken or
// missing. Nobody should delete a repository for that.
//
// It looks for each object and does not read a file's content, so its time
// goes with the number of commits and files, not with their size: a third of
// a second for 20,000 commits. A file that is there but broken inside is not
// found.
func (r *Runner) Check(ctx context.Context, dir string) error {
	// Without the files git keeps to be faster. A collection that was killed,
	// or a copy made during one, can leave an old one, which names objects
	// that are gone and that nothing needs.
	own := []string{"core.commitGraph=false", "core.multiPackIndex=false"}
	out, over, err := r.runWith(ctx, GCTimeout, dir, 64<<10, own, "fsck", "--connectivity-only", "--no-dangling", "--no-progress")
	said := strings.TrimSpace(string(out))
	if over { // git was ended, so there is no status
		if first, _, _ := strings.Cut(said, "\n"); strings.HasPrefix(first, "missing ") || strings.HasPrefix(first, "broken link ") {
			return damaged(ctx, dir, first)
		}
		return errors.New("gitrepo: git fsck says more than there is room for")
	}
	var exit *exec.ExitError
	if !errors.As(err, &exit) {
		return err
	}
	code := exit.ExitCode() // -1 when a signal ended it
	if code <= 0 || code >= fsckNone || code&fsckMissing == 0 || code&^(fsckObject|fsckMissing|fsckRefs) != 0 {
		return err
	}
	first, _, _ := strings.Cut(said, "\n")
	if first == "" {
		first, _, _ = strings.Cut(err.Error(), "\n")
	}
	return damaged(ctx, dir, first)
}

// damaged is what Check answers when git found something missing, first being
// what it said first: ErrDamaged, unless an index could have hidden it.
func damaged(ctx context.Context, dir, first string) error {
	if err := checkIndexes(ctx, dir); err != nil {
		return fmt.Errorf("gitrepo: it is not known what is missing: %w", err)
	}
	return fmt.Errorf("%w: %.200q", ErrDamaged, first)
}

// checkIndexes fails unless every pack of dir has its index, and every index
// is as it was written: it ends with the hash of what comes before. git finds
// no object through an index that is not, while the pack may well hold it, and
// writes the index anew from the pack (git index-pack).
func checkIndexes(ctx context.Context, dir string) error {
	packs := filepath.Join(dir, "objects", "pack")
	entries, err := os.ReadDir(packs)
	if err != nil {
		return err
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, "pack-") { // git's unfinished files
			continue
		}
		if base, ok := strings.CutSuffix(name, ".pack"); ok {
			if _, err := os.Lstat(filepath.Join(packs, base+".idx")); err != nil {
				return fmt.Errorf("the index of objects/pack/%s: %w", name, err)
			}
		}
		if !strings.HasSuffix(name, ".idx") {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := checkIndex(filepath.Join(packs, name)); err != nil {
			return fmt.Errorf("objects/pack/%s: %w", name, err)
		}
	}
	return nil
}

var errBrokenIndex = errors.New("the index is broken")

// checkIndex fails unless the file ends with the hash of what comes before it,
// in either of the hashes git knows.
func checkIndex(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() { // opening a pipe would wait for its writer
		return errBrokenIndex
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	for _, h := range []hash.Hash{sha1.New(), sha256.New()} {
		body := fi.Size() - int64(h.Size())
		if body <= 0 {
			break
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return err
		}
		if _, err := io.CopyN(h, f, body); err != nil {
			return err
		}
		sum := make([]byte, h.Size())
		if _, err := io.ReadFull(f, sum); err != nil {
			return err
		}
		if bytes.Equal(h.Sum(nil), sum) {
			return nil
		}
	}
	return errBrokenIndex
}
