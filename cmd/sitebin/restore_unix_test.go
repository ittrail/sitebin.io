//go:build unix

package main

import (
	"archive/tar"
	"bytes"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

// tarOf writes the entries hs as a plain tar; a file holds as many spaces as
// its header says, a meta.json a container site's settings.
func tarOf(t *testing.T, hs ...*tar.Header) (archive string) {
	t.Helper()
	var b bytes.Buffer
	tw := tar.NewWriter(&b)
	for _, h := range hs {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			b := bytes.Repeat([]byte(" "), int(h.Size))
			if path.Base(h.Name) == "meta.json" {
				copy(b, `{"mode":"container"}`)
			}
			if _, err := tw.Write(b); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	archive = filepath.Join(t.TempDir(), "a.tar")
	if err := os.WriteFile(archive, b.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return archive
}

// Files and folders come back with the permissions the archive has, whatever
// the umask of the restore is and whatever they had there.
func TestRestoreGivesThePermissionsOfTheArchive(t *testing.T) {
	defer syscall.Umask(syscall.Umask(0o077))
	archive := tarOf(t,
		&tar.Header{Name: "sites/abc/files/app/", Typeflag: tar.TypeDir, Mode: 0o775},
		&tar.Header{Name: "sites/abc/files/app/all", Typeflag: tar.TypeReg, Mode: 0o666, Size: 3},
		&tar.Header{Name: "sites/abc/files/app/run", Typeflag: tar.TypeReg, Mode: 0o755, Size: 3},
		&tar.Header{Name: "sites/abc/files/app/mine", Typeflag: tar.TypeReg, Mode: 0o600, Size: 3},
		&tar.Header{Name: "accounts/", Typeflag: tar.TypeDir, Mode: 0o750},
	)
	fresh, there := t.TempDir(), t.TempDir()
	writeTree(t, there, map[string]string{"sites/abc/files/app/all": "", "sites/abc/files/app/run": "", "sites/abc/files/app/mine": ""})
	for _, p := range []string{"", "all", "run", "mine"} {
		if err := os.Chmod(filepath.Join(there, "sites", "abc", "files", "app", p), 0o711); err != nil {
			t.Fatal(err)
		}
	}
	for what, dst := range map[string]string{"fresh": fresh, "over others": there} {
		stderrOf(t, func() {
			if err := restoreData(dst, archive); err != nil {
				t.Fatal(err)
			}
		})
		for p, want := range map[string]fs.FileMode{"sites/abc/files/app": 0o775, "sites/abc/files/app/all": 0o666, "sites/abc/files/app/run": 0o755, "sites/abc/files/app/mine": 0o600, "accounts": 0o750} {
			if fi, err := os.Lstat(filepath.Join(dst, filepath.FromSlash(p))); err != nil || fi.Mode().Perm() != want {
				t.Errorf("%s: %s is %v, %v; want %04o", what, p, fi, err, want)
			}
		}
	}
}

// Two names that are one file now, and two in the archive, are two afterwards.
// What has another name is left as it is under that one.
func TestRestoreWritesIntoNoOtherNameOfAFile(t *testing.T) {
	for _, in := range []string{"sites/abc/files/app/", "accounts/a1/"} {
		src, dst := t.TempDir(), t.TempDir()
		writeTree(t, src, map[string]string{in + "a": "the archive's a", in + "b": "the archive's b"})
		writeTree(t, dst, map[string]string{in + "a": "now"})
		for _, n := range []string{"b", "not in the archive"} {
			if err := os.Link(filepath.Join(dst, in, "a"), filepath.Join(dst, in, n)); err != nil {
				t.Fatal(err)
			}
		}
		archive := filepath.Join(t.TempDir(), "a.tar.gz")
		stderrOf(t, func() {
			if err := errors.Join(backupData(src, archive), restoreData(dst, archive)); err != nil {
				t.Fatal(err)
			}
		})
		for n, want := range map[string]string{"a": "the archive's a", "b": "the archive's b", "not in the archive": "now"} {
			if b, err := os.ReadFile(filepath.Join(dst, in, n)); err != nil || string(b) != want {
				t.Errorf("%s%s holds %q (%v), want %q", in, n, b, err, want)
			}
		}
	}
}

// Everything restored belongs to the user the server runs as, however long its
// path is and whatever its permissions are; what a link leads to stays as it
// is.
func TestRestoreGivesEverythingItsOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("only root can give files away")
	}
	outside := filepath.Join(t.TempDir(), "outside")
	if err := os.WriteFile(outside, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	deep := "sites/abc/files/" + strings.Repeat(strings.Repeat("d", 200)+"/", 30) // more than 4096 bytes
	archive := tarOf(t,
		&tar.Header{Name: "sites/abc/meta.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 20},
		&tar.Header{Name: "sites/xyz/meta.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 20},
		&tar.Header{Name: deep, Typeflag: tar.TypeDir, Mode: 0o500},
		&tar.Header{Name: deep + "file", Typeflag: tar.TypeReg, Mode: 0o400, Size: 2},
		&tar.Header{Name: deep + "link", Typeflag: tar.TypeSymlink, Linkname: "file"},
		&tar.Header{Name: "sites/xyz/files/shut/", Typeflag: tar.TypeDir, Mode: 0},
		&tar.Header{Name: "sites/xyz/files/shut/file", Typeflag: tar.TypeReg, Mode: 0, Size: 2},
		&tar.Header{Name: "sites/xyz/files/made/on/the/way", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2},
	)
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	dst := filepath.Join(t.TempDir(), "incoming")
	linkAt(t, outside, filepath.Join(dst, "other", "link"))
	var warned []string
	if _, err := restoreFrom(dst, f, restoreOpts{Owner: &[2]int{4321, 4322}, Warn: func(m string) { warned = append(warned, m) }}); err != nil || len(warned) > 0 {
		t.Fatalf("restore: %v, %q", err, warned)
	}
	root, err := os.OpenRoot(dst)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	n := 0
	if err := fsx.WalkAll(root, func(p string, _ fs.FileInfo, _ func() (string, error)) error {
		fi, err := root.Lstat(p)
		if err != nil {
			return err
		}
		if st := fi.Sys().(*syscall.Stat_t); st.Uid != 4321 || st.Gid != 4322 {
			t.Errorf("%.80s is of %d:%d", p, st.Uid, st.Gid)
		}
		n++
		return nil
	}, nil); err != nil || n < 40 {
		t.Errorf("looked at %d entries: %v", n, err)
	}
	if own := ownerOf(outside); own[0] != 0 {
		t.Errorf("what a link leads to is of %v now", own)
	}
}

// Zeros come back as a hole: restored, a file that was one for the most part
// takes no more of the disk than before.
func TestRestoreMakesHolesOfZeros(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	files := filepath.Join(src, "sites", "abc", "files")
	if err := os.MkdirAll(files, 0o755); err != nil {
		t.Fatal(err)
	}
	sparse(t, filepath.Join(files, "hollow.db"), 4<<20)
	zeros := make([]byte, 1<<20)
	for name, b := range map[string][]byte{"zeros": zeros, "ends in zeros": append([]byte("start"), zeros...), "small": {0, 0, 1}, "none": {}} {
		if err := os.WriteFile(filepath.Join(files, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatal(err)
	}
	if err := restoreData(dst, archive); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hollow.db", "zeros", "ends in zeros", "small", "none"} {
		p := filepath.Join(dst, "sites", "abc", "files", name)
		want, err1 := os.ReadFile(filepath.Join(files, name))
		got, err2 := os.ReadFile(p)
		if err1 != nil || err2 != nil || !bytes.Equal(want, got) {
			t.Errorf("%s came back with %d bytes, want %d the same (%v, %v)", name, len(got), len(want), err1, err2)
			continue
		}
		f, err := os.Open(p)
		if err != nil {
			t.Fatal(err)
		}
		fi, err := f.Stat()
		if err != nil {
			t.Fatal(err)
		}
		if disk := onDisk(f, fi); disk > 200<<10 {
			t.Errorf("%s takes %d bytes of the disk", name, disk)
		}
		f.Close()
	}
}
