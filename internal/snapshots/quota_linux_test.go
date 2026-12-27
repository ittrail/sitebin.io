package snapshots

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// These tests need root and an ext4 folder mounted with prjquota, which
// SITEBIN_TEST_QUOTA_DIR names: e2e/quota-fs.sh makes one in a container.
func quotaDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("SITEBIN_TEST_QUOTA_DIR")
	if dir == "" {
		t.Skip("SITEBIN_TEST_QUOTA_DIR names no folder with project quotas (e2e/quota-fs.sh)")
	}
	d, err := os.MkdirTemp(dir, "t-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	return d
}

func quotaAgent(t *testing.T, dataDir string) *Client {
	t.Helper()
	srv := httptest.NewServer(NewAgent(AgentConfig{DataDir: dataDir, StateDir: t.TempDir()}).Handler())
	t.Cleanup(srv.Close)
	return NewClientURL(srv.URL, srv.Client())
}

// asApp runs a shell script in dir as the instance's user without any right,
// as a project's container does.
func asApp(t *testing.T, dir, script string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", script)
	cmd.Dir = dir
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 1000, Gid: 1000, NoSetGroups: false}}
	out, _ := cmd.CombinedOutput()
	return string(out)
}

const quotaSite = "abcdefghijklmnopqrstuvwxyz"

func TestQuotaHoldsWhatAnAppWrites(t *testing.T) {
	data := quotaDir(t)
	files := filepath.Join(data, "sites", quotaSite, "files")
	if err := os.MkdirAll(filepath.Join(files, "app", "old"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"app/old/a", "app/b", "c"} {
		if err := os.WriteFile(filepath.Join(files, p), bytes.Repeat([]byte("x"), 1<<20), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/passwd", filepath.Join(files, "app", "out")); err != nil {
		t.Fatal(err)
	}
	filepath.WalkDir(data, func(p string, _ fs.DirEntry, _ error) error { return os.Lchown(p, 1000, 1000) })
	os.Chmod(data, 0o755)

	c, ctx := quotaAgent(t, data), context.Background()
	if err := c.SetQuota(ctx, quotaSite, 20<<20, 50, true); err != nil {
		t.Fatal(err)
	}
	size := func(out string) int {
		n := 0
		fmt.Sscan(strings.TrimSpace(out), &n)
		return n >> 20
	}
	// 3 MB are there: 17 more fit, deleted or not.
	if n := size(asApp(t, files+"/app", `dd if=/dev/zero of=big bs=1M count=60 2>/dev/null; stat -c %s big; rm big`)); n < 15 || n > 17 {
		t.Errorf("an app wrote %d MB into a file, want about 17", n)
	}
	if n := size(asApp(t, files+"/app", `exec 3<>gone; rm gone; dd if=/dev/zero bs=1M count=60 >&3 2>/dev/null; stat -L -c %s /proc/self/fd/3`)); n < 15 || n > 17 {
		t.Errorf("an app wrote %d MB into a deleted file, want about 17", n)
	}
	if n := strings.TrimSpace(asApp(t, files+"/app", `i=0; while [ $i -lt 90 ] && : 2>/dev/null >n$i; do i=$((i+1)); done; ls | grep -c ^n; rm -f n*`)); n == "90" || n == "0" {
		t.Errorf("an app made %s files, want fewer than 50", n)
	}
	if got, err := c.QuotaSites(ctx); err != nil || len(got) != 1 || got[0] != quotaSite {
		t.Errorf("sites with a limit: %v, %v", got, err)
	}

	// Beside the files, Sitebin's own records stay writable.
	if out := asApp(t, filepath.Dir(files), `dd if=/dev/zero of=meta bs=1M count=30 2>/dev/null; stat -c %s meta; rm meta`); size(out) != 30 {
		t.Errorf("the site's own folder is limited too: %q", out)
	}

	// Without a limit there is none.
	if err := c.SetQuota(ctx, quotaSite, 0, 0, false); err != nil {
		t.Fatal(err)
	}
	if n := size(asApp(t, files, `dd if=/dev/zero of=big bs=1M count=60 2>/dev/null; stat -c %s big; rm big`)); n != 60 {
		t.Errorf("after the limit is gone, %d of 60 MB fit", n)
	}
	if got, err := c.QuotaSites(ctx); err != nil || len(got) != 0 {
		t.Errorf("sites with a limit once it is gone: %v, %v", got, err)
	}

	if err := c.SetQuota(ctx, strings.Repeat("q", 26), 1, 1, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("a site that is not there: %v", err)
	}
	if err := os.RemoveAll(files); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc", files); err != nil {
		t.Fatal(err)
	}
	if err := c.SetQuota(ctx, quotaSite, 1<<20, 10, true); err == nil {
		t.Error("a link in place of the files was followed")
	}
}

// What cannot be gone through is said, soon, and the limit holds for all that
// is made from then on where it counts.
func TestQuotaOfFilesThatCannotAllBeCounted(t *testing.T) {
	data := quotaDir(t)
	files := filepath.Join(data, "sites", quotaSite, "files")
	if err := os.MkdirAll(files, 0o755); err != nil {
		t.Fatal(err)
	}
	filepath.WalkDir(data, func(p string, _ fs.DirEntry, _ error) error { return os.Chown(p, 1000, 1000) })
	os.Chmod(data, 0o755)
	c, ctx := quotaAgent(t, data), context.Background()
	check := func(what string, entries int64) {
		t.Helper()
		start := time.Now()
		if err := c.SetQuota(ctx, quotaSite, 20<<20, entries, true); !errors.Is(err, ErrQuotaPart) {
			t.Errorf("%s: %v, want ErrQuotaPart", what, err)
		}
		if d := time.Since(start); d > 10*time.Second {
			t.Errorf("%s took %s", what, d)
		}
		if err := c.SetQuota(ctx, quotaSite, 20<<20, entries, false); err != nil {
			t.Errorf("%s, the limit alone: %v", what, err)
		}
		var n int
		fmt.Sscan(asApp(t, files, `dd if=/dev/zero of=big bs=1M count=60 2>/dev/null; stat -c %s big; rm big`), &n)
		if n>>20 > 20 {
			t.Errorf("%s: an app wrote %d MB past a limit of 20", what, n>>20)
		}
	}
	asApp(t, files, `i=0; while [ $i -lt 700 ] && mkdir d && cd -P d; do i=$((i+1)); done`)
	check("a tree too deep", 5000)
	if err := os.RemoveAll(filepath.Join(files, "d")); err != nil {
		t.Fatal(err)
	}
	asApp(t, files, `mkdir m && cd m && seq 1 3000 | xargs touch`)
	check("more names than twice the entries", 1000)
	if err := c.SetQuota(ctx, quotaSite, 20<<20, 5000, true); err != nil {
		t.Errorf("a tree that can be counted: %v", err)
	}

	gone, cancel := context.WithCancel(ctx)
	cancel()
	if err := setQuota(gone, data, quotaSite, quotaRequest{Bytes: 20 << 20, Entries: 5000, All: true}); err == nil || errors.Is(err, ErrQuotaPart) {
		t.Errorf("a caller that gave up: %v", err)
	}
}

func TestQuotaWhereTheFileSystemKeepsNone(t *testing.T) {
	if os.Getenv("SITEBIN_TEST_QUOTA_DIR") == "" {
		t.Skip("see quotaDir")
	}
	data := t.TempDir()
	if err := os.MkdirAll(filepath.Join(data, "sites", quotaSite, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := quotaAgent(t, data).SetQuota(context.Background(), quotaSite, 1<<20, 10, true); !errors.Is(err, ErrNoQuota) {
		t.Fatalf("got %v, want ErrNoQuota", err)
	}
	if _, err := quotaAgent(t, data).QuotaSites(context.Background()); !errors.Is(err, ErrNoQuota) {
		t.Fatalf("the list: got %v, want ErrNoQuota", err)
	}
}

// Every way of Sitebin's into a limited site: what is staged elsewhere moves
// in and counts there, and what does not fit is refused as too large.
func TestQuotaAndUploads(t *testing.T) {
	data := quotaDir(t)
	os.Chown(data, 1000, 1000)
	os.Chmod(data, 0o755)
	// The test's own program is where only root may run it.
	bin, err := os.ReadFile(os.Args[0])
	if err != nil {
		t.Fatal(err)
	}
	self := filepath.Join(t.TempDir(), "uploader")
	if err := os.WriteFile(self, bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for d := filepath.Dir(self); d != os.TempDir() && d != "/"; d = filepath.Dir(d) {
		os.Chmod(d, 0o755)
	}
	cmd := exec.Command(self, "-test.run=^TestQuotaUploader$", "-test.v")
	cmd.Dir = data
	cmd.Env = append(os.Environ(), "SITEBIN_TEST_QUOTA_UPLOADER="+data, "TMPDIR="+data)
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: 1000, Gid: 1000}}
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	outPipe, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	c, view := quotaAgent(t, data), ""
	sc := bufio.NewScanner(outPipe)
	for sc.Scan() {
		line := sc.Text()
		if v, ok := strings.CutPrefix(line, "SITE "); ok {
			view = v
			if err := c.SetQuota(context.Background(), view, 12<<20, 1000, true); err != nil {
				t.Error(err)
			}
			fmt.Fprintln(in, "limited")
			continue
		}
		t.Log(line)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("the uploader: %v", err)
	}
	root, err := os.OpenRoot(filepath.Join(data, "sites", view, "files"))
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	project := func(name string) uint32 {
		f, _, err := fsx.Open(root, name)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		id, _ := fsx.Project(f)
		return id
	}
	want, n := project("."), 0
	fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			t.Error(err)
		} else if d.IsDir() || d.Type().IsRegular() {
			if n++; project(p) != want {
				t.Errorf("%s is in project %d, want %d", p, project(p), want)
			}
		}
		return nil
	})
	if want == 0 || n < 6 {
		t.Errorf("project %d with %d entries", want, n)
	}
}

// A cluster's node has databases of its own beside the site's files. One that
// is put among them counts there, and the one it replaces does not any more.
func TestQuotaAndANodesDatabases(t *testing.T) {
	data := quotaDir(t)
	st, err := store.New(data, "sitebin.test", 1<<30, 10000)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Update(site, func(m *store.Meta) error { m.Mode = store.ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	copies := store.ClusterReplicasDir + "/" + site.ViewID + "/db/"
	project := func(p string) uint32 {
		t.Helper()
		f, err := os.Open(filepath.Join(data, filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		id, _ := fsx.Project(f)
		return id
	}
	database := func(p string) {
		t.Helper()
		dir := filepath.Join(data, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Join(dir, "app"), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, f := range []string{"mysql.ibd", "app/t.ibd"} {
			if err := os.WriteFile(filepath.Join(dir, f), make([]byte, 1<<20), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	files := "sites/" + site.ViewID + "/files"
	database(files + "/db")
	database(copies + "d-00000001")
	if err := quotaAgent(t, data).SetQuota(context.Background(), site.ViewID, 20<<20, 1000, true); err != nil {
		t.Fatal(err)
	}
	want := project(files)
	check := func(in, out string) {
		t.Helper()
		for _, f := range []string{"", "/mysql.ibd", "/app", "/app/t.ibd"} {
			if got := project(in + f); got != want || want == 0 {
				t.Errorf("%s is in project %d, want %d", in+f, got, want)
			}
			if got := project(out + f); got != 0 {
				t.Errorf("%s is in project %d still", out+f, got)
			}
		}
	}
	check(files+"/db", copies+"d-00000001")
	if err := st.ReplaceVolume(site, "db", copies+"d-00000001", copies+"kept-1"); err != nil {
		t.Fatal(err)
	}
	check(files+"/db", copies+"kept-1")
	if err := st.TakeVolume(site, "db", copies+"d-00000002"); err != nil {
		t.Fatal(err)
	}
	database(files + "/db")
	check(files+"/db", copies+"d-00000002")
}

// TestQuotaUploader is TestQuotaAndUploads's other process, Sitebin as the
// instance's user.
func TestQuotaUploader(t *testing.T) {
	data := os.Getenv("SITEBIN_TEST_QUOTA_UPLOADER")
	if data == "" {
		t.Skip("run by TestQuotaAndUploads")
	}
	st, err := store.New(data, "sitebin.test", 1<<30, 10000)
	if err != nil {
		t.Fatal(err)
	}
	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(site, "index.html", strings.NewReader("before")); err != nil {
		t.Fatal(err)
	}
	fmt.Println("SITE " + site.ViewID)
	if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
		t.Fatal(err)
	}
	mb := func(n int) io.Reader { return bytes.NewReader(make([]byte, n<<20)) }
	staged := func(rel string, n int) error {
		f, err := st.OpenStaged(site, rel, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644, false)
		if err != nil {
			return err
		}
		if _, err := io.Copy(f, mb(n)); err != nil {
			f.Close()
			return err
		}
		return f.Close()
	}
	group := func(begin func(*store.Site) (*store.Replacement, error), files map[string]int) error {
		r, err := begin(site)
		if err != nil {
			return err
		}
		defer r.Abort()
		for p, n := range files {
			if err := r.SaveFile(p, mb(n)); err != nil {
				return err
			}
		}
		return r.Commit()
	}
	for _, step := range []struct {
		name string
		do   func() error
		full bool
	}{
		{"an upload", func() error { return st.SaveFile(site, "a/b.bin", mb(1)) }, false},
		{"a staged file", func() error { return staged("a/c.bin", 1) }, false},
		{"a whole upload", func() error { return group(st.BeginMerge, map[string]int{"d/e/f.bin": 1, "a/b.bin": 1}) }, false},
		{"a replacement", func() error {
			return group(st.BeginReplace, map[string]int{"index.html": 1, "g/h/i.bin": 1, "g/j.bin": 1})
		}, false},
		{"an upload that is too large", func() error { return st.SaveFile(site, "big1", mb(15)) }, true},
		{"a staged file that is too large", func() error { return staged("big2", 15) }, true},
		{"a whole upload that is too large", func() error { return group(st.BeginMerge, map[string]int{"big3": 15}) }, true},
		{"an upload after it", func() error { return st.SaveFile(site, "k.bin", mb(1)) }, false},
	} {
		err := step.do()
		if step.full && !errors.Is(err, store.ErrTooLarge) || !step.full && err != nil {
			t.Errorf("%s: %v", step.name, err)
		}
	}

	// A running project holds a file open that a replacement deletes: it is
	// refused before anything goes, and fits once the project is stopped.
	runs := func(on bool) {
		t.Helper()
		if err := st.Update(site, func(m *store.Meta) error { m.Container = &store.ContainerMeta{Enabled: on}; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	if err := group(st.BeginReplace, map[string]int{"db": 6}); err != nil {
		t.Fatal(err)
	}
	db, err := os.Open(filepath.Join(site.ContentDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	runs(true)
	for name, begin := range map[string]func(*store.Site) (*store.Replacement, error){"a replacement": st.BeginReplace, "a whole upload": st.BeginMerge} {
		if err := group(begin, map[string]int{"db": 8}); !errors.Is(err, store.ErrNoRoom) {
			t.Errorf("%s beside an open file: %v, want ErrNoRoom", name, err)
		}
		if fi, err := os.Stat(filepath.Join(site.ContentDir(), "db")); err != nil || fi.Size() != 6<<20 {
			t.Errorf("%s left %v, %v", name, fi, err)
		}
	}
	if err := group(st.BeginReplace, map[string]int{"db": 3}); err != nil {
		t.Errorf("a replacement that fits beside it: %v", err)
	}
	db.Close()
	runs(false)
	if err := group(st.BeginReplace, map[string]int{"db": 11}); err != nil {
		t.Errorf("a replacement once the project is stopped: %v", err)
	}
	if err := group(st.BeginReplace, map[string]int{"index.html": 1, "g/h/i.bin": 1, "g/j.bin": 1}); err != nil {
		t.Errorf("the last replacement: %v", err)
	}

	// A database rebuilt from its dump takes the place of the copied files.
	// There is no room for both, and the old one's folder is back when there
	// is none for the new one.
	if err := st.Update(site, func(m *store.Meta) error { m.Mode = store.ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(site, "data/copied", mb(6)); err != nil {
		t.Fatal(err)
	}
	folder := store.DatabaseFolder{Folder: "data"}
	rebuilt := func(name string, n int) error {
		rel, err := st.NewDatabaseFolder(site, "db", folder)
		if err != nil {
			return err
		}
		dir := filepath.Join(data, filepath.FromSlash(rel))
		if err := errors.Join(os.Mkdir(filepath.Join(dir, "sub"), 0o700), os.WriteFile(filepath.Join(dir, "sub", name), make([]byte, n<<20), 0o600)); err != nil {
			return err
		}
		return st.SwapDatabaseFolder(site, "db", folder)
	}
	size := func(p string) int64 {
		fi, err := os.Stat(filepath.Join(site.ContentDir(), "data", p))
		if err != nil {
			return -1
		}
		return fi.Size() >> 20
	}
	if err := rebuilt("large", 15); !errors.Is(err, store.ErrTooLarge) || size("copied") != 6 || size("sub/large") != -1 {
		t.Errorf("a database that is too large: %v, and the copied one has %d MB", err, size("copied"))
	}
	if err := rebuilt("new", 7); err != nil || size("copied") != -1 || size("sub/new") != 7 {
		t.Errorf("a rebuilt database: %v, it has %d MB", err, size("sub/new"))
	}
}
