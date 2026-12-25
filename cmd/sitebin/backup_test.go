package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

func writeEvilArchive(t *testing.T, path string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	body := []byte("pwned")
	hdr := &tar.Header{Name: "../../escape.txt", Mode: 0o644, Size: int64(len(body)), Typeflag: tar.TypeReg}
	tw.WriteHeader(hdr)
	tw.Write(body)
	tw.Close()
	gz.Close()
}

func TestBackupRestoreRoundTrip(t *testing.T) {
	src := t.TempDir()
	// a nested file + a symlink (indexes are symlinks in production)
	os.MkdirAll(filepath.Join(src, "sites", "abc", "files"), 0o755)
	os.WriteFile(filepath.Join(src, "sites", "abc", "meta.json"), []byte(`{"id":"abc"}`), 0o644)
	os.WriteFile(filepath.Join(src, "sites", "abc", "files", "index.html"), []byte("hi"), 0o644)
	// a nested folder, a viewer site's _raw content, and a site with no files/
	os.MkdirAll(filepath.Join(src, "sites", "abc", "files", "assets", "img"), 0o755)
	os.WriteFile(filepath.Join(src, "sites", "abc", "files", "assets", "img", "logo.png"), []byte("png"), 0o644)
	os.MkdirAll(filepath.Join(src, "sites", "view", "files", "_raw"), 0o755)
	os.WriteFile(filepath.Join(src, "sites", "view", "files", "_raw", "doc.md"), []byte("# doc"), 0o644)
	os.MkdirAll(filepath.Join(src, "sites", "bare"), 0o755)
	os.WriteFile(filepath.Join(src, "sites", "bare", "meta.json"), []byte(`{"id":"bare"}`), 0o644)
	haveSymlink := false
	if runtime.GOOS != "windows" {
		os.MkdirAll(filepath.Join(src, "edit-index"), 0o755)
		if os.Symlink(filepath.Join("..", "sites", "abc"), filepath.Join(src, "edit-index", "e1")) == nil {
			haveSymlink = true
		}
	}

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}

	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "files", "index.html"))
	if err != nil || string(b) != "hi" {
		t.Fatalf("restored file wrong: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dst, "sites", "abc", "meta.json")); err != nil {
		t.Errorf("meta not restored: %v", err)
	}
	for p, want := range map[string]string{
		"sites/abc/files/assets/img/logo.png": "png",
		"sites/view/files/_raw/doc.md":        "# doc",
		"sites/bare/meta.json":                `{"id":"bare"}`,
	} {
		if b, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(p))); err != nil || string(b) != want {
			t.Errorf("%s not restored: %q %v", p, b, err)
		}
	}
	if haveSymlink {
		fi, err := os.Lstat(filepath.Join(dst, "edit-index", "e1"))
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("symlink not restored as symlink: %v", err)
		}
	}
}

func TestRestoreRejectsUnsafePath(t *testing.T) {
	// build a malicious tar with a path escaping the root, then ensure restore refuses.
	dir := t.TempDir()
	archive := filepath.Join(dir, "evil.tar.gz")
	writeEvilArchive(t, archive)
	if err := restoreData(filepath.Join(dir, "data"), archive); err == nil {
		t.Fatal("restore accepted a path-escaping archive")
	}
}

// A symlink in an archive that points outside the data root, followed by a
// regular entry written THROUGH it, would land outside the root — the
// lexical guard sees a path under the root and the filesystem follows the
// link. Such a link is skipped (an hourly archive can hold one a container
// made, and one link must not cost the whole restore), so the entry beneath
// it lands in a real folder inside the root.
func TestRestoreSkipsSymlinksThatEscapeTheRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need elevation on windows")
	}
	base := t.TempDir()
	outside := filepath.Join(base, "outside")
	os.MkdirAll(outside, 0o755)
	archive := filepath.Join(base, "evil.tar.gz")
	f, _ := os.Create(archive)
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "escape", Typeflag: tar.TypeSymlink, Linkname: "../outside", Mode: 0o777})
	body := []byte("pwned")
	tw.WriteHeader(&tar.Header{Name: "escape/pwned.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
	tw.Write(body)
	tw.WriteHeader(&tar.Header{Name: "abs", Typeflag: tar.TypeSymlink, Linkname: "/etc", Mode: 0o777})
	ok := []byte("ok")
	tw.WriteHeader(&tar.Header{Name: "sites/x/files/ok.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(ok))})
	tw.Write(ok)
	tw.Close()
	gz.Close()
	f.Close()

	root := filepath.Join(base, "data")
	if err := restoreData(root, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(outside, "pwned.txt")); err == nil {
		t.Fatal("a file was written outside the data root")
	}
	for _, l := range []string{"escape", "abs"} {
		if fi, err := os.Lstat(filepath.Join(root, l)); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			t.Errorf("%s was restored as a link out of the root", l)
		}
	}
	if b, err := os.ReadFile(filepath.Join(root, "sites", "x", "files", "ok.txt")); err != nil || string(b) != "ok" {
		t.Errorf("the rest of the archive was not restored: %q %v", b, err)
	}
}

// Borg's export-tar writes a plain tar; restore takes it as it takes gzip.
func TestRestoreReadsAPlainTar(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	tw.WriteHeader(&tar.Header{Name: "sites/abc/", Typeflag: tar.TypeDir, Mode: 0o755})
	body := []byte("plain")
	tw.WriteHeader(&tar.Header{Name: "sites/abc/meta.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
	tw.Write(body)
	tw.Close()
	root := t.TempDir()
	n, err := restoreFrom(root, &buf, restoreOpts{})
	if err != nil || n != 2 {
		t.Fatalf("restoreFrom = %d, %v; want 2 entries", n, err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "sites", "abc", "meta.json")); err != nil || string(b) != "plain" {
		t.Fatalf("restored %q %v", b, err)
	}
	// an empty stream is an empty archive, not an error
	if n, err := restoreFrom(t.TempDir(), bytes.NewReader(nil), restoreOpts{}); err != nil || n != 0 {
		t.Fatalf("empty stream: %d, %v", n, err)
	}
}

// The restore command needs nothing but the data directory: a recovery on a
// fresh machine must not first have to reproduce the instance's settings.
func TestRestoreDataDirComesFromTheEnvironmentAlone(t *testing.T) {
	t.Setenv("SITEBIN_DATA_DIR", "")
	if got := dataDirFromEnv(); got != "/data" {
		t.Errorf("default data dir = %q", got)
	}
	t.Setenv("SITEBIN_DATA_DIR", "/srv/sb")
	if got := dataDirFromEnv(); got != "/srv/sb" {
		t.Errorf("data dir = %q", got)
	}
}

// What a container leaves in a site folder — a link out of the data root and a
// unix socket — must neither abort the backup nor make its restore refuse
// the whole archive. Both are skipped; everything else survives.
func TestBackupSkipsContainerDebris(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links and sockets are the production platform's")
	}
	src := t.TempDir()
	files := filepath.Join(src, "sites", "abc", "files", "app")
	os.MkdirAll(files, 0o755)
	os.WriteFile(filepath.Join(files, "index.js"), []byte("ok"), 0o644)
	if err := os.Symlink("/etc", filepath.Join(files, "out")); err != nil {
		t.Skipf("symlink: %v", err)
	}
	if err := os.Symlink("index.js", filepath.Join(files, "inside")); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(files, "s.sock")
	l, err := net.Listen("unix", sock)
	if err != nil {
		t.Skipf("unix socket: %v", err)
	}
	defer l.Close()

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	out := filepath.Join(dst, "sites", "abc", "files", "app")
	if b, err := os.ReadFile(filepath.Join(out, "index.js")); err != nil || string(b) != "ok" {
		t.Errorf("file not restored: %q %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(out, "out")); !os.IsNotExist(err) {
		t.Error("an escaping link was archived")
	}
	if _, err := os.Lstat(filepath.Join(out, "s.sock")); !os.IsNotExist(err) {
		t.Error("a socket was archived")
	}
	if fi, err := os.Lstat(filepath.Join(out, "inside")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("a link inside the root was lost: %v", err)
	}
}

// tmp/ holds the zip spool and replace staging, and a site folder can hold a
// commit's .replace-commit-* directory: in-flight uploads, not data. They are
// left out of the backup — they change under the walk and nothing restores
// them to any use.
func TestBackupSkipsUploadsInFlight(t *testing.T) {
	src := t.TempDir()
	site := filepath.Join(src, "sites", "abc")
	for _, d := range []string{
		filepath.Join(site, "files"),
		filepath.Join(site, ".replace-commit-1234"),
		filepath.Join(src, "tmp", "replace-abc-99"),
	} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(site, "meta.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(site, "files", "index.html"), []byte("ok"), 0o644)
	os.WriteFile(filepath.Join(site, ".replace-commit-1234", "half.html"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(src, "tmp", "replace-abc-99", "part.bin"), []byte("x"), 0o644)
	os.WriteFile(filepath.Join(src, "tmp", "sitebin-zip-1"), []byte("x"), 0o644)
	// a user's own folder that merely shares the name is content, and kept
	userDir := filepath.Join(site, "files", ".replace-notes")
	os.MkdirAll(userDir, 0o755)
	os.WriteFile(filepath.Join(userDir, "n.txt"), []byte("mine"), 0o644)

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "files", "index.html")); err != nil || string(b) != "ok" {
		t.Errorf("site content not restored: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "files", ".replace-notes", "n.txt")); err != nil || string(b) != "mine" {
		t.Errorf("a user's folder named .replace-* was left out: %q %v", b, err)
	}
	for _, gone := range []string{
		filepath.Join(dst, "tmp"),
		filepath.Join(dst, "sites", "abc", ".replace-commit-1234"),
	} {
		if _, err := os.Lstat(gone); !os.IsNotExist(err) {
			t.Errorf("%s was archived", gone)
		}
	}
}

// The analytics salts are left out: a backup kept longer than two days
// would keep the salts that make a day's visitor ids linkable again. A
// site's own analytics folder is data, and stays in.
func TestBackupSkipsAnalyticsSalts(t *testing.T) {
	src := t.TempDir()
	salts := filepath.Join(src, "analytics", "salts")
	events := filepath.Join(src, "sites", "abc", "analytics", "events")
	for _, d := range []string{salts, events, filepath.Join(src, "sites", "abc", "files", "analytics", "salts")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(salts, "2026-11-04"), []byte("secret-salt"), 0o600)
	os.WriteFile(filepath.Join(events, "2026-11-04.jsonl"), []byte(`{"t":1}`+"\n"), 0o644)
	os.WriteFile(filepath.Join(src, "sites", "abc", "meta.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(src, "sites", "abc", "files", "analytics", "salts", "page.html"), []byte("mine"), 0o644)

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "analytics", "salts")); !os.IsNotExist(err) {
		t.Errorf("the salts were archived: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "analytics", "events", "2026-11-04.jsonl")); err != nil || len(b) == 0 {
		t.Errorf("a site's analytics were left out: %q %v", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "files", "analytics", "salts", "page.html")); err != nil || string(b) != "mine" {
		t.Errorf("a site's own folder named analytics/salts was left out: %q %v", b, err)
	}
}

// A file that disappears between the walk listing it and the backup reading
// it — a meta.json.tmp renamed into place, a staging file removed — is
// skipped; it does not abort the whole backup or corrupt the archive.
func TestBackupToleratesAFileThatVanishes(t *testing.T) {
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "sites", "abc"), 0o755)
	os.WriteFile(filepath.Join(src, "sites", "abc", "meta.json"), []byte("{}"), 0o644)
	vanishing := filepath.Join(src, "sites", "abc", "meta.json.tmp")
	os.WriteFile(vanishing, []byte("x"), 0o644)

	real := openForBackup
	openForBackup = func(r *os.Root, name string) (*os.File, error) {
		if name == "sites/abc/meta.json.tmp" {
			return nil, &os.PathError{Op: "open", Path: vanishing, Err: os.ErrNotExist}
		}
		return real(r, name)
	}
	defer func() { openForBackup = real }()

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("a vanished file aborted the backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "sites", "abc", "meta.json")); err != nil {
		t.Errorf("meta.json not restored: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dst, "sites", "abc", "meta.json.tmp")); !os.IsNotExist(err) {
		t.Error("the vanished file was archived")
	}
}

// A file that shrinks between the header claiming its size and the copy —
// a WebDAV PUT truncating it in place, a database checkpoint — must not
// abort the backup: the entry is padded to the size the header promised.
func TestCopyPaddedFillsAFileThatShrank(t *testing.T) {
	var out bytes.Buffer
	short, err := copyPadded(&out, bytes.NewReader([]byte("abc")), 8)
	if err != nil {
		t.Fatal(err)
	}
	if !short {
		t.Error("a short read was not reported")
	}
	if got := out.Bytes(); !bytes.Equal(got, []byte("abc\x00\x00\x00\x00\x00")) {
		t.Errorf("padded copy = %q", got)
	}
	out.Reset()
	short, err = copyPadded(&out, bytes.NewReader([]byte("abcdefghij")), 4)
	if err != nil || short || out.String() != "abcd" {
		t.Errorf("a file that grew: %q short=%v err=%v", out.String(), short, err)
	}
}

// A regular file swapped for a link after the walk saw it must not be
// followed: the backup would store the link target's content as the file's.
func TestBackupDoesNotFollowAFileSwappedForALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("O_NOFOLLOW is the production platform's")
	}
	src := t.TempDir()
	os.MkdirAll(filepath.Join(src, "sites", "abc", "files"), 0o755)
	secret := filepath.Join(src, ".secret")
	os.WriteFile(secret, []byte("instance secret"), 0o600)
	victim := filepath.Join(src, "sites", "abc", "files", "page.html")
	os.WriteFile(victim, []byte("page"), 0o644)

	real := openContent
	openContent = func(e fsx.Entry) (*os.File, fs.FileInfo, error) {
		if e.Path == "page.html" { // the swap happens between the lstat and the open
			os.Remove(victim)
			if err := os.Symlink(secret, victim); err != nil {
				t.Fatal(err)
			}
		}
		return real(e)
	}
	defer func() { openContent = real }()

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "files", "page.html")); err == nil && string(b) == "instance secret" {
		t.Fatal("the backup followed a swapped-in link and stored the secret as the page")
	}
}

// A directory swapped for a link while the walk is busy with an earlier
// sibling: WalkDir still holds the old entry saying "directory" and would
// descend into the link's target unless the callback says SkipDir.
func TestBackupDoesNotDescendIntoADirectorySwappedForALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links are the production platform's")
	}
	src := t.TempDir()
	outside := t.TempDir()
	os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("outside secret"), 0o644)
	files := filepath.Join(src, "sites", "abc", "files")
	os.MkdirAll(filepath.Join(files, "b"), 0o755)
	os.WriteFile(filepath.Join(files, "a.txt"), []byte("a"), 0o644)
	os.WriteFile(filepath.Join(files, "b", "page.html"), []byte("page"), 0o644)

	real := openContent
	openContent = func(e fsx.Entry) (*os.File, fs.FileInfo, error) {
		if e.Path == "a.txt" { // b is swapped while a.txt is being read
			os.RemoveAll(filepath.Join(files, "b"))
			if err := os.Symlink(outside, filepath.Join(files, "b")); err != nil {
				t.Fatal(err)
			}
		}
		return real(e)
	}
	defer func() { openContent = real }()

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "sites", "abc", "files", "b", "secret.txt")); err == nil {
		t.Fatal("the backup descended into a directory swapped for a link and archived what it points at")
	}
}

// A file a container made unreadable (chmod 000) inside a customer site must
// not stop the backup of the whole instance: it is reported and skipped.
func TestBackupSkipsAnUnreadableFileInsideASite(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("permission bits bind a non-root user on the production platform")
	}
	src := t.TempDir()
	files := filepath.Join(src, "sites", "abc", "files")
	os.MkdirAll(files, 0o755)
	os.WriteFile(filepath.Join(src, "sites", "abc", "meta.json"), []byte("{}"), 0o644)
	locked := filepath.Join(files, "locked.db")
	os.WriteFile(locked, []byte("x"), 0o644)
	os.Chmod(locked, 0)
	defer os.Chmod(locked, 0o644)

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("an unreadable site file stopped the backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "sites", "abc", "meta.json")); err != nil {
		t.Errorf("the rest of the site was not backed up: %v", err)
	}
}

// The last window: a directory swapped for a link AFTER it was checked and
// before the walk reads it. The link points at another site — inside the data
// root, so no link check objects to it. Read through the site's own root, it
// leads nowhere: the other site's files never end up in this site's backup.
func TestBackupSiteContentNeverLeavesTheSite(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links are the production platform's")
	}
	src := t.TempDir()
	mine := filepath.Join(src, "sites", "abc", "files")
	theirs := filepath.Join(src, "sites", "xyz", "files")
	os.MkdirAll(filepath.Join(mine, "b"), 0o755)
	os.MkdirAll(theirs, 0o755)
	os.WriteFile(filepath.Join(mine, "b", "page.html"), []byte("mine"), 0o644)
	os.WriteFile(filepath.Join(theirs, "secret.txt"), []byte("another customer's"), 0o644)

	afterDirCheck = func(rel string) {
		if rel == "sites/abc/files/b" {
			os.RemoveAll(filepath.Join(mine, "b"))
			if err := os.Symlink(filepath.Join("..", "..", "xyz", "files"), filepath.Join(mine, "b")); err != nil {
				t.Fatal(err)
			}
		}
	}
	defer func() { afterDirCheck = nil }()

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "files", "b", "secret.txt")); err == nil {
		t.Fatalf("another site's file was archived inside this site: %q", b)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "xyz", "files", "secret.txt")); err != nil || string(b) != "another customer's" {
		t.Errorf("the other site itself was not backed up: %q %v", b, err)
	}
}

// A container swaps a folder the walk has already listed while the walk is
// still inside it: the next entry's Lstat fails through the swapped parent.
// That is what a container did, so it is skipped — one site must not abort
// the backup of every other.
func TestBackupSkipsAFolderSwappedWhileInsideIt(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("links are the production platform's")
	}
	for _, kind := range []string{"link-out", "file"} {
		t.Run(kind, func(t *testing.T) {
			src := t.TempDir()
			files := filepath.Join(src, "sites", "abc", "files")
			os.MkdirAll(filepath.Join(files, "b"), 0o755)
			os.WriteFile(filepath.Join(files, "b", "1.txt"), []byte("one"), 0o644)
			os.WriteFile(filepath.Join(files, "b", "2.txt"), []byte("two"), 0o644)
			os.MkdirAll(filepath.Join(src, "sites", "xyz", "files"), 0o755)
			os.WriteFile(filepath.Join(src, "sites", "xyz", "files", "other.txt"), []byte("other"), 0o644)
			outside := t.TempDir()
			real := openContent
			openContent = func(e fsx.Entry) (*os.File, fs.FileInfo, error) {
				f, fi, err := real(e)
				if e.Path == "b/1.txt" {
					os.RemoveAll(filepath.Join(files, "b"))
					if kind == "link-out" {
						os.Symlink(outside, filepath.Join(files, "b"))
					} else {
						os.WriteFile(filepath.Join(files, "b"), []byte("now a file"), 0o644)
					}
				}
				return f, fi, err
			}
			defer func() { openContent = real }()
			archive := filepath.Join(t.TempDir(), "backup.tar.gz")
			if err := backupData(src, archive); err != nil {
				t.Fatalf("one site's container aborted the whole backup: %v", err)
			}
			dst := t.TempDir()
			if err := restoreData(dst, archive); err != nil {
				t.Fatalf("restore: %v", err)
			}
			if b, err := os.ReadFile(filepath.Join(dst, "sites", "xyz", "files", "other.txt")); err != nil || string(b) != "other" {
				t.Errorf("the other site was not backed up: %q %v", b, err)
			}
		})
	}
}

// A site's Git repository lives in its folder beside files/ (sites/<id>/git/),
// and the backup walks the whole data root: it is in every backup.
func TestBackupIncludesRepository(t *testing.T) {
	src := t.TempDir()
	site := filepath.Join(src, "sites", "abc")
	pack := filepath.Join(site, "git", "objects", "pack", "pack-1.pack")
	os.MkdirAll(filepath.Join(site, "files"), 0o755)
	os.MkdirAll(filepath.Dir(pack), 0o755)
	os.WriteFile(filepath.Join(site, "meta.json"), []byte(`{"id":"abc"}`), 0o644)
	os.WriteFile(filepath.Join(site, "git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644)
	os.WriteFile(pack, []byte("PACK"), 0o644)

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	got := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(tr)
		got[h.Name] = string(b)
	}
	for name, want := range map[string]string{
		"sites/abc/git/HEAD":                     "ref: refs/heads/main\n",
		"sites/abc/git/objects/pack/pack-1.pack": "PACK",
	} {
		if got[name] != want {
			t.Errorf("%s in the archive: %q, want %q (archive holds %d entries)", name, got[name], want, len(got))
		}
	}
}

// A complete backup leaves a note for the operator's health view: when, how
// many entries, and the archive's size as written. The note is never archived
// itself, so a restored instance does not claim the backup it came from.
func TestBackupNotesItselfAndNeverArchivesTheNote(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "sites", "abc", "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(src, "sites", "abc", "meta.json"), []byte("{}"), 0o644)
	os.WriteFile(filepath.Join(src, "sites", "abc", "files", "index.html"), []byte("<h1>hi</h1>"), 0o644)

	archive := filepath.Join(t.TempDir(), "first.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	m, ok, err := store.ReadBackupMark(src)
	if err != nil || !ok {
		t.Fatalf("no note after a complete backup: ok=%v err=%v", ok, err)
	}
	fi, err := os.Stat(archive)
	if err != nil {
		t.Fatal(err)
	}
	if m.Bytes != fi.Size() {
		t.Errorf("note says %d bytes, the archive has %d", m.Bytes, fi.Size())
	}
	if m.Entries == 0 || time.Since(m.At) > time.Minute {
		t.Errorf("note = %+v", m)
	}

	// The second backup runs with the first one's note in the data folder.
	second := filepath.Join(t.TempDir(), "second.tar.gz")
	if err := backupData(src, second); err != nil {
		t.Fatalf("backup: %v", err)
	}
	dst := t.TempDir()
	if err := restoreData(dst, second); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dst, store.BackupMarkFile)); !os.IsNotExist(err) {
		t.Errorf("the note was archived: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "files", "index.html")); err != nil || string(b) != "<h1>hi</h1>" {
		t.Errorf("site content lost: %q %v", b, err)
	}
}

// writeTree writes each slash path of files below root with its body, 0600,
// making the folders on the way.
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// writeTarFiles writes a gzip-compressed tar as an older build (or a plain
// tar tool) made it: each name in order, a folder when it ends in "/", else
// a file with its body.
func writeTarFiles(t *testing.T, path string, names []string, bodies map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz := gzip.NewWriter(f)
	tw := tar.NewWriter(gz)
	for _, n := range names {
		h := &tar.Header{Name: n, Mode: 0o600, Typeflag: tar.TypeReg, Size: int64(len(bodies[n])), ModTime: time.Now()}
		if strings.HasSuffix(n, "/") {
			h.Typeflag, h.Mode, h.Size = tar.TypeDir, 0o700, 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := tw.Write([]byte(bodies[n])); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
}

// archiveEntries reads a backup archive into its entries: each name and what
// it holds ("dir", "link:<target>" or "file:<body>").
func archiveEntries(t *testing.T, path string) map[string]string {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	out := map[string]string{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		switch h.Typeflag {
		case tar.TypeDir:
			out[h.Name] = "dir"
		case tar.TypeSymlink:
			out[h.Name] = "link:" + h.Linkname
		default:
			b, err := io.ReadAll(tr)
			if err != nil {
				t.Fatal(err)
			}
			out[h.Name] = "file:" + string(b)
		}
	}
}

// treeEntries is the tree below root in archiveEntries' form, without the
// paths skip names (and what is below them).
func treeEntries(t *testing.T, root string, skip func(rel string) bool) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, p)
		if err != nil || rel == "." {
			return err
		}
		rel = filepath.ToSlash(rel)
		if skip(rel) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		switch {
		case d.Type()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = "link:" + target
		case d.IsDir():
			out[rel] = "dir"
		case !d.Type().IsRegular():
			out[rel] = d.Type().String() // a pipe: reading it would wait
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = "file:" + string(b)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// below lists the names of entries that lie below prefix, sorted.
func below(entries map[string]string, prefix string) []string {
	var out []string
	for n := range entries {
		if strings.HasPrefix(n, prefix) {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

func TestClusterLeftOut(t *testing.T) {
	for rel, want := range map[string]bool{
		"cluster":                           false,
		"cluster/id":                        false,
		"cluster/cluster.json":              true,
		"cluster/ca":                        true,
		"cluster/ca/ca.key":                 true,
		"cluster/node":                      true,
		"cluster/node/node.key":             true,
		"cluster/node/peers.json":           true,
		"cluster/node/journal/00000001.seg": true,
		"cluster/inbox/n":                   true,
		"cluster/diverged/d/f":              true,
		"cluster/lock":                      true,
		"cluster/left":                      true,
		"cluster/restored":                  true,
		"cluster/id.tmp-1":                  true,
		// the first segment in any case: on a case-insensitive file system
		// it is the same folder
		"CLUSTER/ca/ca.key":                true,
		"Cluster/id":                       true,
		"CLUSTER/ID":                       true,
		"cluster/ID":                       true,
		"clusters/x":                       false,
		"clusterx":                         false,
		"sites/abc/files/cluster/node.key": false,
		"sites/abc/meta.json":              false,
	} {
		if got := clusterLeftOut(rel); got != want {
			t.Errorf("clusterLeftOut(%q) = %v, want %v", rel, got, want)
		}
	}
}

// A member's cluster folder holds its identity in the cluster: the state,
// the CA key, its own key, its peers' fingerprints, the journal, the inbox,
// the set-asides and its markers. None of it is data, so an archive holds
// only cluster/id of cluster/: the installation's id, which a licence binds
// to.
func TestBackupLeavesOutClusterButTheID(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"sites/abc/meta.json":        `{"id":"abc"}`,
		"sites/abc/files/index.html": "hi",
		"cluster/cluster.json":       `{"cluster_id":"c1","epoch":3}`,
		"cluster/ca/ca.key":          "the CA key",
		"cluster/node/node.key":      "the node key",
		"cluster/node/peers.json":    `{"node-b":{"fingerprint":"sha256:ab"}}`,
		"cluster/node/journal/x":     "records",
		"cluster/inbox/n":            "a change note",
		"cluster/diverged/d/f":       "set aside",
		"cluster/lock":               "",
		"cluster/left":               `{"cluster_id":"c0"}`,
		"cluster/id":                 "the-cluster-id\n",
	})
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	got := archiveEntries(t, archive)
	if names := below(got, "cluster/"); !slices.Equal(names, []string{"cluster/id"}) {
		t.Fatalf("the archive holds %v of cluster/, want only cluster/id", names)
	}
	if got["cluster/id"] != "file:the-cluster-id\n" || got["cluster"] != "dir" {
		t.Errorf("cluster = %q, cluster/id = %q", got["cluster"], got["cluster/id"])
	}
	if got["sites/abc/files/index.html"] != "file:hi" || got["sites/abc/meta.json"] != `file:{"id":"abc"}` {
		t.Errorf("the sites were not archived: %v", got)
	}
}

// A single instance's backup is what it was before cluster mode, byte for
// byte, but for cluster/lock: it carries cluster/id.
func TestBackupOfASingleInstanceCarriesTheID(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		".secret":                     "s3cret",
		"accounts/u1/account.json":    `{"id":"u1"}`,
		"license/trial-start":         "2026-10-01T00:00:00Z",
		"sites/abc/meta.json":         `{"id":"abc"}`,
		"sites/abc/files/index.html":  "<h1>hi</h1>",
		"sites/abc/files/a/b/c.txt":   "deep",
		"sites/abc/provenance.jsonl":  `{"action":"create"}` + "\n",
		"sites/def/meta.json":         `{"id":"def"}`,
		"analytics/sites/abc/x.jsonl": "{}\n",
		"cluster/id":                  "the-cluster-id\n",
		"cluster/lock":                "",
	})
	want := treeEntries(t, src, func(rel string) bool { return rel == "cluster/lock" })
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatalf("backup: %v", err)
	}
	got := archiveEntries(t, archive)
	for n, w := range want {
		if got[n] != w {
			t.Errorf("%s: archived %q, want %q", n, got[n], w)
		}
	}
	for n := range got {
		if _, ok := want[n]; !ok {
			t.Errorf("%s archived, but it is not in the tree or is left out", n)
		}
	}
	if got["cluster/id"] != "file:the-cluster-id\n" {
		t.Errorf("cluster/id = %q", got["cluster/id"])
	}
}

// memberRoot writes a live member's data folder: a site and the node's
// whole cluster folder.
func memberRoot(t *testing.T) string {
	t.Helper()
	live := t.TempDir()
	writeTree(t, live, map[string]string{
		"sites/abc/meta.json":                `{"id":"abc"}`,
		"sites/abc/files/index.html":         "live",
		"cluster/cluster.json":               `{"cluster_id":"live","epoch":4}`,
		"cluster/id":                         "live-id\n",
		"cluster/ca/ca.key":                  "live CA key",
		"cluster/ca/ca.crt":                  "live CA cert",
		"cluster/node/node.key":              "live node key",
		"cluster/node/node.json":             `{"node_id":"n1"}`,
		"cluster/node/peers.json":            `{"node-b":{}}`,
		"cluster/node/journal/00000001.seg":  "records",
		"cluster/node/staging/abc/plan.json": "a staged apply",
		"cluster/inbox/n":                    "a change note",
		"cluster/lock":                       "",
	})
	return live
}

// withoutJournal is a recorded cluster folder without the node's journal
// and staging area, which a restore removes.
func withoutJournal(s storetest.Snapshot) storetest.Snapshot {
	out := storetest.Snapshot{}
	for p, n := range s {
		if p == "node/journal" || strings.HasPrefix(p, "node/journal/") || p == "node/staging" || strings.HasPrefix(p, "node/staging/") {
			continue
		}
		out[p] = n
	}
	return out
}

// checkRestoredMarker fails unless dir/cluster/restored holds an RFC 3339
// UTC time of the last minute, readable by its owner only.
func checkRestoredMarker(t *testing.T, dir string) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(store.ClusterRestoredFile))
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("no restore marker: %v", err)
	}
	s := strings.TrimSpace(string(b))
	at, err := time.Parse(time.RFC3339, s)
	if err != nil || !strings.HasSuffix(s, "Z") || time.Since(at) > time.Minute || time.Until(at) > time.Minute {
		t.Errorf("marker = %q (%v), want the restore's time, RFC 3339 in UTC", b, err)
	}
	if fi, err := os.Stat(p); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("marker mode: %v %v", fi.Mode(), err)
	}
}

// `sitebin restore` on a member keeps the node's own cluster folder as it
// is -- an archive of another member cannot give it that node's id, state
// or keys -- without its journal and staging area, and marks the folder
// restored. The sites are the archive's.
func TestRestoreOnAMemberKeepsItsClusterFolder(t *testing.T) {
	live := memberRoot(t)
	archive := filepath.Join(t.TempDir(), "other.tar.gz")
	names := []string{
		"sites/", "sites/abc/", "sites/abc/meta.json", "sites/abc/files/", "sites/abc/files/index.html",
		"sites/def/", "sites/def/meta.json",
		"cluster/", "cluster/cluster.json", "cluster/id", "cluster/node/", "cluster/node/node.key", "cluster/restored",
	}
	writeTarFiles(t, archive, names, map[string]string{
		"sites/abc/meta.json":        `{"id":"abc"}`,
		"sites/abc/files/index.html": "archived",
		"sites/def/meta.json":        `{"id":"def"}`,
		"cluster/cluster.json":       `{"cluster_id":"other","epoch":9}`,
		"cluster/id":                 "other-id\n",
		"cluster/node/node.key":      "other node key",
		"cluster/restored":           "2020-01-01T00:00:00Z\n",
	})
	before := storetest.Take(t, filepath.Join(live, "cluster"), storetest.Options{})
	if err := restoreData(live, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	after := storetest.Take(t, filepath.Join(live, "cluster"), storetest.Options{Skip: func(rel string, _ bool) bool { return rel == "restored" }})
	if diff := storetest.Diff(withoutJournal(before), after); len(diff) > 0 {
		t.Fatalf("the restore changed the node's cluster folder:\n%s", strings.Join(diff, "\n"))
	}
	for _, gone := range []string{"cluster/node/journal", "cluster/node/staging"} {
		if _, err := os.Lstat(filepath.Join(live, filepath.FromSlash(gone))); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	checkRestoredMarker(t, live)
	for p, want := range map[string]string{
		"sites/abc/files/index.html": "archived",
		"sites/def/meta.json":        `{"id":"def"}`,
	} {
		if b, err := os.ReadFile(filepath.Join(live, filepath.FromSlash(p))); err != nil || string(b) != want {
			t.Errorf("%s = %q %v, want the archive's %q", p, b, err, want)
		}
	}
}

// A restore that wrote nothing — an archive that fails at its first read —
// leaves a member's folder as it was: no marker, and the journal and the
// staged applies stay for the node's next start.
func TestRestoreThatWritesNothingLeavesAMemberAlone(t *testing.T) {
	for name, body := range map[string]string{
		"no archive":       strings.Repeat("not a tar header ", 64),
		"a broken gzip":    "\x1f\x8b" + strings.Repeat("x", 64),
		"a truncated tar":  strings.Repeat("\x00", 100) + "x",
		"an empty archive": "",
	} {
		t.Run(name, func(t *testing.T) {
			live := memberRoot(t)
			archive := filepath.Join(t.TempDir(), "broken")
			if err := os.WriteFile(archive, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			before := storetest.Take(t, live, storetest.Options{})
			err := restoreData(live, archive)
			if name != "an empty archive" && err == nil {
				t.Fatal("the restore of a broken archive succeeded")
			}
			if diff := storetest.Diff(before, storetest.Take(t, live, storetest.Options{})); len(diff) > 0 {
				t.Fatalf("a restore that wrote nothing changed the folder (%v):\n%s", err, strings.Join(diff, "\n"))
			}
		})
	}
}

// A regular entry where the tree holds a link — one a container made, out
// of the data root — replaces the link: nothing is written through it, so
// nothing outside the root changes.
func TestRestoreReplacesALinkOutOfTheRoot(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need elevation on windows")
	}
	base := t.TempDir()
	root, victim := filepath.Join(base, "data"), filepath.Join(base, "outside", "victim")
	writeTree(t, base, map[string]string{"outside/victim": "outside the root", "data/sites/abc/files/index.html": "site"})
	link := filepath.Join(root, "sites", "abc", "files", "k")
	if err := os.Symlink(victim, link); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(base, "a.tar.gz")
	writeTarFiles(t, archive, []string{"sites/", "sites/abc/", "sites/abc/files/", "sites/abc/files/k"}, map[string]string{"sites/abc/files/k": "archived"})
	if err := restoreData(root, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "outside the root" {
		t.Errorf("the file outside the root = %q: the restore wrote through the link", b)
	}
	fi, err := os.Lstat(link)
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("k is not a regular file: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(link); string(b) != "archived" {
		t.Errorf("k = %q, want the archive's", b)
	}
}

// A link inside the root is a link a restore keeps, and it must not carry
// the cluster files in by another name: an entry through a link to
// cluster/, a regular entry where a link to a cluster file was restored,
// and a hard link to one are all kept off a member's cluster folder.
func TestRestoreNeverWritesThroughALinkIntoCluster(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks need elevation on windows")
	}
	live := memberRoot(t)
	archive := filepath.Join(t.TempDir(), "links.tar")
	f, err := os.Create(archive)
	if err != nil {
		t.Fatal(err)
	}
	tw := tar.NewWriter(f)
	reg := func(name, body string) {
		tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o600, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.WriteHeader(&tar.Header{Name: "sites/abc/files/", Typeflag: tar.TypeDir, Mode: 0o755})
	tw.WriteHeader(&tar.Header{Name: "sites/abc/files/c", Typeflag: tar.TypeSymlink, Linkname: "../../../cluster", Mode: 0o777})
	tw.WriteHeader(&tar.Header{Name: "sites/abc/files/c/fresh/", Typeflag: tar.TypeDir, Mode: 0o755})
	reg("sites/abc/files/c/node/node.key", "through a folder link")
	reg("sites/abc/files/c/id", "through a folder link\n")
	tw.WriteHeader(&tar.Header{Name: "sites/abc/files/k", Typeflag: tar.TypeSymlink, Linkname: "../../../cluster/node/node.key", Mode: 0o777})
	reg("sites/abc/files/k", "over the link")
	tw.WriteHeader(&tar.Header{Name: "sites/abc/files/h", Typeflag: tar.TypeLink, Linkname: "sites/abc/files/c/node/node.key"})
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	f.Close()

	before := storetest.Take(t, filepath.Join(live, "cluster"), storetest.Options{})
	if err := restoreData(live, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	after := storetest.Take(t, filepath.Join(live, "cluster"), storetest.Options{Skip: func(rel string, _ bool) bool { return rel == "restored" }})
	if diff := storetest.Diff(withoutJournal(before), after); len(diff) > 0 {
		t.Fatalf("an entry reached the node's cluster folder through a link:\n%s", strings.Join(diff, "\n"))
	}
	k := filepath.Join(live, "sites", "abc", "files", "k")
	if fi, err := os.Lstat(k); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("the regular entry k did not replace the link: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(k); string(b) != "over the link" {
		t.Errorf("k = %q, want the archive's body", b)
	}
	if _, err := os.Lstat(filepath.Join(live, "sites", "abc", "files", "h")); !os.IsNotExist(err) {
		t.Errorf("the hard link to a cluster file was made: %v", err)
	}
}

// An archive an older build made on a member holds the whole cluster folder.
// Restored onto an empty folder it gives a single instance that keeps the
// cluster id, never a clone of that member: of cluster/ only cluster/id is
// extracted, however the archive spells the names, and no marker is
// written.
func TestRestoreOntoAnEmptyFolderIsASingleInstance(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "older.tar.gz")
	names := []string{
		"sites/", "sites/abc/", "sites/abc/meta.json",
		"cluster/", "cluster/cluster.json", "cluster/id",
		"cluster/ca/", "cluster/ca/ca.key", "/cluster/ca/ca.crt",
		"cluster/node/", "cluster/node/node.key", "./cluster/node/node.json", "cluster/node/journal/", "cluster/node/journal/00000001.seg",
		"cluster/lock", "cluster/restored",
	}
	writeTarFiles(t, archive, names, map[string]string{
		"sites/abc/meta.json":               `{"id":"abc"}`,
		"cluster/cluster.json":              `{"cluster_id":"member","epoch":2}`,
		"cluster/id":                        "member-id\n",
		"cluster/ca/ca.key":                 "the CA key",
		"/cluster/ca/ca.crt":                "the CA cert",
		"cluster/node/node.key":             "the node key",
		"./cluster/node/node.json":          `{"node_id":"n1"}`,
		"cluster/node/journal/00000001.seg": "records",
		"cluster/restored":                  "2020-01-01T00:00:00Z\n",
	})
	dst := filepath.Join(t.TempDir(), "data")
	if err := restoreData(dst, archive); err != nil {
		t.Fatalf("restore: %v", err)
	}
	got := treeEntries(t, filepath.Join(dst, "cluster"), func(string) bool { return false })
	if len(got) != 1 || got["id"] != "file:member-id\n" {
		t.Fatalf("cluster/ holds %v, want only id", got)
	}
	if b, err := os.ReadFile(filepath.Join(dst, "sites", "abc", "meta.json")); err != nil || string(b) != `{"id":"abc"}` {
		t.Errorf("the site was not restored: %q %v", b, err)
	}
}

// stderrOf is what fn writes to the standard error, where the commands tell
// the operator what they did.
func stderrOf(t *testing.T, fn func()) string {
	t.Helper()
	f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	old := os.Stderr
	os.Stderr = f
	defer func() { os.Stderr = old }()
	fn()
	b, err := os.ReadFile(f.Name())
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// A backup from before a site became a container site leaves its app's files,
// a database and its passwords among them, in what is a file site again. The
// operator learns which sites those are and that anybody can read the files;
// of a site that stays as it was there is nothing to say.
func TestRestoreNamesSitesWhoseAppFilesArePublicNow(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"sites/abc/meta.json":        `{"id":"abc","mode":"webserver"}`,
		"sites/abc/files/index.html": "page",
		"sites/app/meta.json":        `{"id":"app","mode":"container"}`,
		"sites/app/files/x.js":       "x",
		"sites/doc/meta.json":        `{"id":"doc","mode":"viewer"}`,
		"sites/doc/files/a.md":       "a",
		"sites/new/meta.json":        `{"id":"new","mode":"webserver"}`,
		"sites/new/files/index.html": "new",
	})
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatal(err)
	}
	dst := t.TempDir()
	restore := func() string {
		t.Helper()
		return stderrOf(t, func() {
			if err := restoreData(dst, archive); err != nil {
				t.Errorf("restore: %v", err)
			}
		})
	}
	const warning = "were in container mode"
	if said := restore(); strings.Contains(said, warning) {
		t.Errorf("a restore into an empty folder warns:\n%s", said)
	}
	writeTree(t, dst, map[string]string{
		"sites/abc/meta.json":       `{"id":"abc","mode":"container"}`,
		"sites/abc/files/app/.env":  "PASSWORD=x",
		"sites/abc/files/data/pg/f": "rows",
		"sites/app/files/app/.env":  "PASSWORD=x",
		"sites/doc/meta.json":       `{"id":"doc","mode":"container"}`,
		"sites/other/meta.json":     `{"id":"other","mode":"container"}`,
		"sites/other/files/x.js":    "x",
	})
	said := restore()
	_, tail, ok := strings.Cut(said, warning)
	if !ok {
		t.Fatalf("nothing says that the apps' files are still there:\n%s", said)
	}
	for _, want := range []string{"sites/abc", "sites/doc", "publicly reachable", "not scanned"} {
		if !strings.Contains(tail, want) {
			t.Errorf("the warning lacks %q:\n%s", want, said)
		}
	}
	for _, not := range []string{"sites/app", "sites/new", "sites/other"} {
		if strings.Contains(said, not) {
			t.Errorf("the warning names %s, which stayed as it was:\n%s", not, said)
		}
	}
	if said := restore(); strings.Contains(said, warning) {
		t.Errorf("restoring once more, over a file site, warns again:\n%s", said)
	}
}

// A site's settings are archived before its files, so that the owner they name
// is not one who got the site after the files were read.
func TestBackupReadsASitesSettingsBeforeItsFiles(t *testing.T) {
	src := t.TempDir()
	writeTree(t, src, map[string]string{
		"sites/abc/files/index.html": "abc", "sites/abc/meta.json": "{}", "sites/abc/stats.json": "{}",
		"sites/bare/meta.json": "{}", "sites/xyz/files/index.html": "xyz", "sites/xyz/meta.json": "{}",
	})
	archive := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := backupData(src, archive); err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(archive)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for tr := tar.NewReader(gz); ; {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			got = append(got, strings.TrimPrefix(h.Name, "sites/"))
		}
	}
	if want := "abc/meta.json abc/files/index.html abc/stats.json bare/meta.json xyz/meta.json xyz/files/index.html"; strings.Join(got, " ") != want {
		t.Errorf("the archive holds %q, want %q", got, want)
	}
}

// cutTar writes names and bodies as writeTarFiles does, and leaves the archive
// broken off inside the last file's content.
func cutTar(t *testing.T, path string, names []string, bodies map[string]string) {
	t.Helper()
	last := names[len(names)-1]
	bodies[last] += strings.Repeat("x", 2048)
	whole := filepath.Join(t.TempDir(), "whole.tar.gz")
	writeTarFiles(t, whole, names, bodies)
	f, err := os.Open(whole)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(gz)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, b[:bytes.LastIndexByte(b, 'x')-1000], 0o644); err != nil {
		t.Fatal(err)
	}
}

// A restore that stopped names those it already turned into file sites.
func TestRestoreThatStopsNamesThemToo(t *testing.T) {
	archive := filepath.Join(t.TempDir(), "a.tar")
	cutTar(t, archive,
		[]string{"sites/abc/files/index.html", "sites/abc/meta.json", "sites/xyz/files/index.html"},
		map[string]string{"sites/abc/files/index.html": "page", "sites/abc/meta.json": `{"id":"abc","mode":"webserver"}`})
	dst := t.TempDir()
	writeTree(t, dst, map[string]string{
		"sites/abc/meta.json": `{"id":"abc","mode":"container"}`, "sites/abc/files/app/.env": "PASSWORD=x",
		"sites/xyz/meta.json": `{"id":"xyz","mode":"container"}`, "sites/xyz/files/app": "x"})
	said := stderrOf(t, func() {
		if err := restoreData(dst, archive); backupExit(err) != 1 {
			t.Errorf("the restore of half an archive said %v", err)
		}
	})
	if !strings.Contains(said, "publicly reachable") || !strings.Contains(said, "sites/abc") {
		t.Errorf("nothing names the site that was restored:\n%s", said)
	}
	if strings.Contains(said, "sites/xyz") {
		t.Errorf("a site that is in container mode still is named:\n%s", said)
	}
	if _, err := os.Lstat(filepath.Join(dst, "sites", "xyz", "files", "index.html")); !os.IsNotExist(err) {
		t.Errorf("half a file was left as if it were whole: %v", err)
	}
}

// An entry of a site that cannot be written costs the site this entry. It is
// named, and everything else is restored.
func TestRestoreGoesOnPastWhatItCannotRestore(t *testing.T) {
	for name, live := range map[string]string{
		"sites/abc/files/app/x.txt": "sites/abc/files/app/x.txt/in.txt", // a folder where a file goes
		"sites/abc/stats.json":      "sites/abc/stats.json/in.txt",      // outside the content
		"sites/abc/files/z/":        "",                                 // files/ itself is no folder
	} {
		dst := t.TempDir()
		if live == "" {
			live = "sites/abc/files"
		}
		writeTree(t, dst, map[string]string{live: "in the way"})
		names := []string{"sites/abc/meta.json", name, "sites/xyz/meta.json", "sites/xyz/files/index.html"}
		archive := filepath.Join(t.TempDir(), "a.tar.gz")
		writeTarFiles(t, archive, names, map[string]string{"sites/abc/meta.json": "{}", name: "x", "sites/xyz/meta.json": "{}", "sites/xyz/files/index.html": "xyz"})
		var err error
		said := stderrOf(t, func() { err = restoreData(dst, archive) })
		if backupExit(err) != 3 {
			t.Errorf("%s: the restore said %v (exit code %d), want 3", name, err, backupExit(err))
		}
		if !strings.Contains(said, "could not be restored: 1\n") || !strings.Contains(said, `sites/abc: 1, such as "`+strings.TrimSuffix(name, "/")+`" (`) {
			t.Errorf("%s is not named:\n%s", name, said)
		}
		if b, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(live))); err != nil || string(b) != "in the way" {
			t.Errorf("%s: what is not in the archive is %q now, %v", name, b, err)
		}
		for _, p := range []string{"sites/abc/meta.json", "sites/xyz/meta.json", "sites/xyz/files/index.html"} {
			if _, err := os.Stat(filepath.Join(dst, filepath.FromSlash(p))); err != nil {
				t.Errorf("%s: not restored: %v", name, err)
			}
		}
	}
}

// A file makes room for the folder the archive has in its place, and an empty
// folder for the file.
func TestRestorePutsTheArchivesKindInPlace(t *testing.T) {
	for name, live := range map[string]string{
		"sites/abc/files/app/":        "sites/abc/files/app",
		"sites/abc/files/app/b/y.txt": "sites/abc/files/app",
		"sites/abc/files/app/x.txt":   "sites/abc/files/app/x.txt/",
	} {
		dst := t.TempDir()
		if strings.HasSuffix(live, "/") {
			if err := os.MkdirAll(filepath.Join(dst, filepath.FromSlash(live)), 0o755); err != nil {
				t.Fatal(err)
			}
		} else {
			writeTree(t, dst, map[string]string{live: "in the way"})
		}
		archive := filepath.Join(t.TempDir(), "a.tar.gz")
		writeTarFiles(t, archive, []string{name}, map[string]string{name: "x"})
		var err error
		said := stderrOf(t, func() { err = restoreData(dst, archive) })
		fi, serr := os.Lstat(filepath.Join(dst, filepath.FromSlash(name)))
		if err != nil || serr != nil || fi.IsDir() != strings.HasSuffix(name, "/") || !strings.Contains(said, "in their place: 1\n") {
			t.Errorf("%s: %v, %v, %v\n%s", name, err, fi, serr, said)
		}
	}
}

// What cannot be written of the instance's own files still ends the restore,
// and so does an archive that cannot be read, or a full disk.
func TestRestoreEndsWithoutTheInstancesOwnFiles(t *testing.T) {
	archive, name := filepath.Join(t.TempDir(), "a.tar.gz"), "accounts/a1/account.json"
	writeTarFiles(t, archive, []string{name}, map[string]string{name: "x"})
	dst := t.TempDir()
	writeTree(t, dst, map[string]string{name + "/in.txt": "in the way"})
	if err := restoreData(dst, archive); backupExit(err) != 1 || !strings.Contains(err.Error(), `"`+name+`"`) {
		t.Errorf("the restore said %v; want an error that names the entry", err)
	}
	for err, want := range map[error]bool{
		&fs.PathError{Op: "write", Err: syscall.ENOSPC}: true,
		archiveError{io.ErrUnexpectedEOF}:               true,
		&fs.PathError{Op: "open", Err: syscall.EACCES}:  false,
		errFolderInPlace: false,
	} {
		if endsRestore(err) != want {
			t.Errorf("%v ends the restore: %v, want %v", err, !want, want)
		}
	}
}

// A backup of a data folder whose sites are missing is refused, and leaves the
// archive that is there already alone.
func TestBackupRefusesWhileTheSitesAreMissing(t *testing.T) {
	src := t.TempDir()
	st, err := store.New(src, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.Create(); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "sites"), filepath.Join(t.TempDir(), "sites")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "sites"), 0o755); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	if err := os.WriteFile(archive, []byte("the last good one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := backupData(src, archive); !errors.Is(err, store.ErrSitesLost) || backupExit(err) != 1 {
		t.Fatalf("backupData = %v (exit %d), want ErrSitesLost and 1", err, backupExit(err))
	}
	if b, err := os.ReadFile(archive); err != nil || string(b) != "the last good one" {
		t.Errorf("the archive was touched: %q, %v", b, err)
	}
}
