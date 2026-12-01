package store

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// commitCaddyKey stages the Caddy key unit caddy/<key> and commits plan p to
// it.
func (f *applyFixture) commitCaddyKey(key string, p func(st *Staged, unit string) Plan) {
	f.t.Helper()
	unit := "caddy/" + key
	st, err := f.a.Stage(unit, []string{unit})
	if err != nil {
		f.t.Fatal(err)
	}
	if err := st.Commit(p(st, unit), nil); err != nil {
		f.t.Fatal(err)
	}
}

// deleteCaddyKey commits a Caddy key unit the writer no longer holds.
func (f *applyFixture) deleteCaddyKey(key string) {
	f.t.Helper()
	f.commitCaddyKey(key, func(_ *Staged, unit string) Plan {
		return Plan{Unit: unit, Entries: []Entry{}, Delete: []string{unit}}
	})
}

// A Caddy key's deletion takes the folders it leaves empty with it, up to
// but never including caddy/ itself, as Caddy's file_system does;
// a folder that still holds something stays.
func TestCommitCaddyKeyGoneRemovesEmptiedFolders(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	for _, k := range []string{
		"certificates/i/a.test/a.test.crt", "certificates/i/a.test/a.test.key", "certificates/i/b.test/b.test.crt",
		"ocsp/x", "pki/authorities/local/root.crt", "pki/authorities/local/root.key", "last_clean.json",
	} {
		f.write("caddy/"+k, k, applyT0, 0o600)
	}

	f.deleteCaddyKey("certificates/i/a.test/a.test.crt")
	if !f.exists("caddy/certificates/i/a.test") {
		t.Fatal("a folder that still holds a key went")
	}
	f.deleteCaddyKey("certificates/i/a.test/a.test.key")
	if f.exists("caddy/certificates/i/a.test") {
		t.Error("the emptied site folder is still there")
	}
	if !f.exists("caddy/certificates/i/b.test/b.test.crt") {
		t.Error("the issuer folder lost another site's key")
	}

	f.deleteCaddyKey("ocsp/x")
	if f.exists("caddy/ocsp") {
		t.Error("the emptied ocsp folder is still there")
	}
	f.deleteCaddyKey("pki/authorities/local/root.crt")
	f.deleteCaddyKey("pki/authorities/local/root.key")
	if f.exists("caddy/pki") {
		t.Error("the emptied pki folders are still there")
	}

	// The last keys: every folder below caddy/ goes, caddy/ stays.
	f.deleteCaddyKey("certificates/i/b.test/b.test.crt")
	f.deleteCaddyKey("last_clean.json")
	ents, err := os.ReadDir(f.abs("caddy"))
	if err != nil {
		t.Fatalf("caddy/ itself went: %v", err)
	}
	if len(ents) != 0 {
		t.Errorf("caddy/ still holds %v", ents)
	}
	if left := f.stagingLeft(); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}
}

// The removal of emptied folders never goes through a link. A plan whose
// key lies below a link is refused before it starts, so the link here comes
// in after the deletions: caddy/a, holding the emptied a/b, is swapped for a
// link to that same folder moved elsewhere. Neither the link nor the empty
// folder behind it may go.
func TestCommitCaddyKeyGoneNeverThroughALink(t *testing.T) {
	if !canSymlink(t) {
		t.Skip("no symlinks on this host")
	}
	f := newApplyFixture(t, applyOptions())
	const key = "a/b/k"
	f.write("caddy/"+key, "k", applyT0, 0o600)
	if err := os.MkdirAll(f.abs("elsewhere"), 0o755); err != nil {
		t.Fatal(err)
	}
	unit := "caddy/" + key
	st, err := f.a.Stage(unit, []string{unit})
	if err != nil {
		t.Fatal(err)
	}
	swap := func(step string) error {
		if step != stepFinal {
			return nil
		}
		if !f.exists("caddy/a/b") || f.exists("caddy/"+key) {
			t.Error("at the last step the key is not gone, or its folder is")
		}
		if err := os.Rename(f.abs("caddy/a"), f.abs("elsewhere/a")); err != nil {
			return err
		}
		return os.Symlink(filepath.Join("..", "elsewhere", "a"), f.abs("caddy/a"))
	}
	if err := st.Commit(Plan{Unit: unit, Entries: []Entry{}, Delete: []string{unit}}, swap); err != nil {
		t.Fatal(err)
	}
	if !f.exists("elsewhere/a/b") {
		t.Error("the empty folder behind the link was removed")
	}
	if fi, err := os.Lstat(f.abs("caddy/a")); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Errorf("the link itself: %v %v", fi, err)
	}
}

// A follower makes the folders below caddy/ 0700, as Caddy's file_system
// does: they name every domain and the ACME account. The
// key stays the writer's mode; caddy/ itself is Sitebin's 0755.
func TestCommitCaddyFoldersAre0700(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	const key = "certificates/i/a.test/a.test.crt"
	f.commitCaddyKey(key, func(st *Staged, unit string) Plan {
		return Plan{Unit: unit, Entries: []Entry{stageFile(t, st, unit, "cert", applyT0, 0o600)}, Delete: []string{}}
	})
	if f.read("caddy/"+key) != "cert" {
		t.Fatal("the key was not placed")
	}
	if runtime.GOOS == "windows" {
		t.Log("Windows has no unix modes: the mode checks are left out")
		return
	}
	for rel, want := range map[string]os.FileMode{
		"caddy":                       0o755,
		"caddy/certificates":          0o700,
		"caddy/certificates/i":        0o700,
		"caddy/certificates/i/a.test": 0o700,
		"caddy/" + key:                0o600,
	} {
		fi, err := os.Lstat(f.abs(rel))
		if err != nil {
			t.Fatal(err)
		}
		if got := fi.Mode().Perm(); got != want {
			t.Errorf("%s: mode %o, want %o", rel, got, want)
		}
	}
}
