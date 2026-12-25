package store

import (
	"archive/zip"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// escapeLink plants what a container can create in a volume folder: a link
// out of the site. The target holds a secret the site must never reach.
// Skips where the platform will not make symlinks (Windows without the
// privilege); the production platform always can.
func escapeLink(t *testing.T, site *Site) (secret string) {
	t.Helper()
	outside := t.TempDir()
	secret = filepath.Join(outside, "secret")
	if err := os.WriteFile(secret, []byte("instance-secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(site.FilesDir(), "app")
	if err := os.MkdirAll(app, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(app, "out")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if err := os.Symlink(secret, filepath.Join(app, "secret-link")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	return secret
}

func TestSymlinkConfinementRead(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	escapeLink(t, site)

	for _, p := range []string{"app/out/secret", "app/secret-link"} {
		b, err := s.ReadContentFile(site, p)
		if err == nil {
			t.Errorf("ReadContentFile(%q) followed a link out of the site: %q", p, b)
		}
	}
}

func TestSymlinkConfinementWrite(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	secret := escapeLink(t, site)

	if err := s.SaveFile(site, "app/out/planted", strings.NewReader("x")); err == nil {
		t.Error("SaveFile wrote through a link out of the site")
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(secret), "planted")); err == nil {
		t.Error("a file appeared outside the site")
	}
	// Writing onto the link itself replaces the link, never its target.
	if err := s.SaveFile(site, "app/secret-link", strings.NewReader("new")); err != nil {
		t.Fatalf("SaveFile over a link: %v", err)
	}
	if b, _ := os.ReadFile(secret); string(b) != "instance-secret" {
		t.Errorf("the link's target was overwritten: %q", b)
	}
}

func TestSymlinkConfinementDelete(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	secret := escapeLink(t, site)

	if err := s.DeleteFile(site, "app/out/secret"); err == nil {
		t.Error("DeleteFile removed a file through a link out of the site")
	}
	if _, err := os.Stat(secret); err != nil {
		t.Errorf("the secret is gone: %v", err)
	}
}

func TestSymlinkConfinementZipAndList(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	escapeLink(t, site)
	if err := s.SaveFile(site, "app/index.js", strings.NewReader("ok")); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := s.ZipContent(site, &buf); err != nil {
		t.Fatalf("ZipContent: %v", err)
	}
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range zr.File {
		if f.Name != "app/index.js" {
			t.Errorf("zip contains %q", f.Name)
		}
	}

	files, err := s.ListFiles(site)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0].Path != "app/index.js" {
		t.Errorf("listing = %+v, want only app/index.js", files)
	}
}

func TestPurgeSpecials(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	secret := escapeLink(t, site)

	n, err := s.PurgeSpecials(site)
	if err != nil || n != 2 {
		t.Fatalf("PurgeSpecials = %d, %v; want 2", n, err)
	}
	if _, err := os.Stat(secret); err != nil {
		t.Errorf("purging a link removed its target: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(site.FilesDir(), "app", "out")); !os.IsNotExist(err) {
		t.Error("link survived the purge")
	}
}

func TestPrepareVolume(t *testing.T) {
	s, r := observed(t)
	site, _, _ := s.Create()
	r.take()

	rel, err := s.PrepareVolume(site, "db")
	if err != nil {
		t.Fatalf("PrepareVolume: %v", err)
	}
	sameSet(t, "a new volume folder", r.take(), want(SiteUnit(site.ViewID)))
	if want := "sites/" + site.ViewID + "/files/db"; rel != want {
		t.Errorf("rel = %q, want %q", rel, want)
	}
	if fi, err := os.Stat(filepath.Join(site.FilesDir(), "db")); err != nil || !fi.IsDir() {
		t.Error("folder was not created")
	}
	// idempotent, and nothing changed: nothing marked
	if _, err := s.PrepareVolume(site, "db"); err != nil {
		t.Errorf("second PrepareVolume: %v", err)
	}
	if got := r.take(); len(got) != 0 {
		t.Errorf("an existing volume folder marked %v", got)
	}
	for _, bad := range []string{"", ".", "..", "a/b", "a/", "/a", "./a", "a/.", "a/../b", ".hidden", "..a", "_raw", "_sitebin", "..\\x", "meta.json"} {
		if _, err := s.PrepareVolume(site, bad); !errors.Is(err, ErrBadPath) {
			t.Errorf("PrepareVolume(%q) = %v, want ErrBadPath", bad, err)
		}
	}
}

// Where the runtime mounts something inside a volume, the folders are made
// beforehand, as Sitebin's own.
func TestPrepareMountPoint(t *testing.T) {
	s, r := observed(t)
	site, _, _ := s.Create()
	write(t, site, "app/file", "x")
	r.take()
	for _, p := range []string{"var/data", ".next/cache", "file/x"} {
		err := s.PrepareMountPoint(site, "app", p)
		if (err != nil) != (p == "file/x") {
			t.Errorf("PrepareMountPoint(%q) = %v", p, err)
		}
		if fi, err := os.Stat(filepath.Join(site.FilesDir(), "app", filepath.FromSlash(p))); p != "file/x" && (err != nil || !fi.IsDir()) {
			t.Errorf("%s was not made: %v", p, err)
		}
	}
	sameSet(t, "new mount points", r.take(), want(SiteUnit(site.ViewID)))
	if err := s.PrepareMountPoint(site, "app", "var/data"); err != nil {
		t.Errorf("the second time = %v", err)
	}
	if got := r.take(); len(got) != 0 {
		t.Errorf("a mount point that was there marked %v", got)
	}
	for _, bad := range [][2]string{{"app", ""}, {"app", "."}, {"app", "../x"}, {"app", "/x"}, {"..", "x"}, {"", "x"}, {"_raw", "x"}} {
		if err := s.PrepareMountPoint(site, bad[0], bad[1]); !errors.Is(err, ErrBadPath) {
			t.Errorf("PrepareMountPoint(%q, %q) = %v, want ErrBadPath", bad[0], bad[1], err)
		}
	}
	if err := s.PrepareMountPoint(site, "app", strings.Repeat("d/", MaxFolderDepth)+"d"); !errors.Is(err, ErrTooDeep) {
		t.Errorf("a mount point nested too deep = %v, want ErrTooDeep", err)
	}
}

// A link in the volume leads to a place inside the container, not here: what
// it seems to lead to on this disk is never touched.
func TestPrepareMountPointStaysInTheVolume(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	write(t, site, "app/file", "x")
	write(t, site, "other/file", "x")
	outside := t.TempDir()
	for name, to := range map[string]string{"abs": outside, "up": "../other"} {
		if err := os.Symlink(to, filepath.Join(site.FilesDir(), "app", name)); err != nil {
			t.Skip("no symlinks here:", err)
		}
		if err := s.PrepareMountPoint(site, "app", name+"/data"); err == nil {
			t.Errorf("a mount point behind the link %s -> %s was made", name, to)
		}
	}
	for _, d := range []string{outside, filepath.Join(site.FilesDir(), "other")} {
		if _, err := os.Lstat(filepath.Join(d, "data")); !os.IsNotExist(err) {
			t.Errorf("a folder was made in %s", d)
		}
	}
}

func TestPrepareVolumeRefusesLink(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if err := os.Symlink(t.TempDir(), filepath.Join(site.FilesDir(), "evil")); err != nil {
		t.Skipf("cannot create symlinks here: %v", err)
	}
	if _, err := s.PrepareVolume(site, "evil"); err == nil {
		t.Error("PrepareVolume accepted a link as a volume folder")
	}
}

func TestReadCompose(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if _, err := s.ReadCompose(site); !errors.Is(err, ErrNotFound) {
		t.Errorf("no compose: %v, want ErrNotFound", err)
	}
	if err := s.SaveFile(site, ComposeFile, strings.NewReader("services: {}\n")); err != nil {
		t.Fatal(err)
	}
	b, err := s.ReadCompose(site)
	if err != nil || string(b) != "services: {}\n" {
		t.Errorf("ReadCompose = %q, %v", b, err)
	}
	big := strings.Repeat("#", MaxComposeBytes+1)
	if err := s.SaveFile(site, ComposeFile, strings.NewReader(big)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ReadCompose(site); !errors.Is(err, ErrTooLarge) {
		t.Errorf("oversized compose: %v, want ErrTooLarge", err)
	}
}

func TestContainerUpstream(t *testing.T) {
	m := &ContainerMeta{
		Enabled: true,
		Status:  ContainerRunning,
		Services: []ContainerService{
			{Name: "app", Host: "sb-x-app.sb-x", Ports: []int{3000, 3001}},
			{Name: "db", Host: "sb-x-db.sb-x"},
		},
	}
	cases := []struct {
		endpoint string
		want     string
		ok       bool
	}{
		{"app:3000", "sb-x-app.sb-x:3000", true},
		{"app:3001", "sb-x-app.sb-x:3001", true},
		{"app:3002", "", false}, // not declared under http:
		{"db:3306", "", false},  // a service without http: has no address
		{"other:80", "", false},
		{"app", "", false},
		{"", "", false},
	}
	for _, c := range cases {
		got, ok := m.Upstream(c.endpoint)
		if got != c.want || ok != c.ok {
			t.Errorf("Upstream(%q) = %q,%v want %q,%v", c.endpoint, got, ok, c.want, c.ok)
		}
	}
	m.Status = ContainerStopped
	if _, ok := m.Upstream("app:3000"); ok {
		t.Error("a stopped project was routed")
	}
	m.Status, m.Enabled = ContainerRunning, false
	if _, ok := m.Upstream("app:3000"); ok {
		t.Error("a disabled project was routed")
	}
	var nilMeta *ContainerMeta
	if _, ok := nilMeta.Upstream("app:3000"); ok {
		t.Error("nil meta routed")
	}
}

// A container's name alone is one any network Sitebin is on may answer, so a
// state recorded without the network is never dialled as it stands: the
// network is the project's own, which the name says.
func TestContainerUpstreamAlwaysNamesTheNetwork(t *testing.T) {
	cases := []struct{ service, host, want string }{
		{"app", "sb-x-app", "sb-x-app.sb-x:3000"},
		{"my-app", "sb-x-my-app", "sb-x-my-app.sb-x:3000"},
		{"x", "sb-x-x", "sb-x-x.sb-x:3000"},
		// Recorded with its network, also a cluster node's own: as it is.
		{"app", "sb-x-app.sb-x", "sb-x-app.sb-x:3000"},
		{"app", "sb-x-app.sb-x.node-a", "sb-x-app.sb-x.node-a:3000"},
	}
	for _, c := range cases {
		m := &ContainerMeta{Enabled: true, Status: ContainerRunning,
			Services: []ContainerService{{Name: c.service, Host: c.host, Ports: []int{3000}}}}
		if got, ok := m.Upstream(c.service + ":3000"); got != c.want || !ok {
			t.Errorf("host %q: Upstream = %q,%v want %q", c.host, got, ok, c.want)
		}
	}
}

// Which compose file a project last ran with. A state recorded before that
// was kept has it in the applied hash, if the project ever ran.
func TestContainerRanWith(t *testing.T) {
	at := time.Now()
	for name, c := range map[string]struct {
		meta *ContainerMeta
		want string
	}{
		"recorded":                 {&ContainerMeta{RanHash: "f1", AppliedHash: "f2", AppliedAt: &at}, "f1"},
		"from before, ran":         {&ContainerMeta{AppliedHash: "f1", AppliedAt: &at}, "f1"},
		"from before, never ran":   {&ContainerMeta{AppliedHash: "f1", Status: ContainerError}, ""},
		"nobody knows with which":  {&ContainerMeta{RanHash: "unknown", AppliedHash: "f2", AppliedAt: &at}, "unknown"},
		"new":                      {&ContainerMeta{Enabled: true}, ""},
		"a site without a project": {nil, ""},
	} {
		if got := c.meta.RanWith(); got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

func TestContainerModeHasNoFileCap(t *testing.T) {
	s := newTestStore(t)
	site, _, _ := s.Create()
	if s.EffMaxFiles(site) != 100 {
		t.Fatalf("webserver cap = %d", s.EffMaxFiles(site))
	}
	if err := s.Update(site, func(m *Meta) error { m.Mode = ModeContainer; return nil }); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 150; i++ {
		if err := s.SaveFile(site, fmt.Sprintf("app/f%03d.txt", i), strings.NewReader("")); err != nil {
			t.Fatalf("file %d: %v", i, err)
		}
	}
}
