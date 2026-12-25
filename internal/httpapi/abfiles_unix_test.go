//go:build unix

package httpapi

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The two versions of a test, when one of them was a container site once: what
// its containers left in its folder.

// A pipe is no file of a version: no visitor's request waits for one, no
// check before a start reads it, and a take-over leaves it where it is.
func TestATestPassesPipesBy(t *testing.T) {
	p, _ := abAccounts(t)
	editMeta(t, p.env, p.b, func(m *store.Meta) { m.Container = &store.ContainerMeta{} })
	saveFiles(t, p.env, p.a, map[string]string{"chat.html": "a"})
	dir := p.b.FilesDir()
	pipes := []string{
		fsxtest.Pipe(t, filepath.Join(dir, "app.js")),
		fsxtest.Pipe(t, filepath.Join(dir, "chat.html")),
		fsxtest.Pipe(t, filepath.Join(dir, "chat", "index.html")),
	}
	fsxtest.Socket(t, filepath.Join(dir, "sock"))
	if err := os.Symlink("app.js", filepath.Join(dir, "link.js")); err != nil {
		t.Fatal(err)
	}

	fsxtest.Within(t, "the check and the start", pipes, func() { p.startIt(t) })
	editMeta(t, p.env, p.a, func(m *store.Meta) { m.Test.ID, m.Test.Versions[0].Share = abTestID, 20 })
	editMeta(t, p.env, p.b, func(m *store.Meta) { m.TestOf = p.a.ViewID })
	host := p.a.ViewID + "." + p.cfg.ViewDomain
	for _, uri := range []string{"/app.js", "/link.js", "/sock", "/chat/"} {
		fsxtest.Within(t, uri, pipes, func() {
			if w := visitAs(t, p.env, visitorB, host, uri, nil); w.Code != 404 {
				t.Errorf("%s = %d, want 404", uri, w.Code)
			}
		})
	}
	fsxtest.Within(t, "a page only the other version has", pipes, func() {
		if got := folderOf(t, p.env, visitorB, host, "/chat.html"); got != p.a.ViewID {
			t.Errorf("/chat.html comes from %s, want the version that has the file", got)
		}
	})

	fsxtest.Within(t, "the take-over", pipes, func() {
		wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	})
	for _, name := range []string{"app.js", "chat.html", "chat", "sock", "link.js"} {
		if _, err := os.Lstat(filepath.Join(p.a.FilesDir(), name)); !os.IsNotExist(err) {
			t.Errorf("%s was taken over: %v", name, err)
		}
	}
}

// A version B that cannot be read as a whole is no version: the take-over says
// which folder or file it is and changes nothing.
func TestATakeOverNeedsAllOfTheOtherSite(t *testing.T) {
	deep := func(t *testing.T, site *store.Site, folders int) {
		t.Helper()
		dir := filepath.Join(site.FilesDir(), "app", strings.Repeat("d/", folders-1))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("b"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, c := range map[string]struct {
		do   func(t *testing.T, site *store.Site)
		want []string
	}{
		"a closed folder": {func(t *testing.T, site *store.Site) { unreadable["closed"](t, site, "app") }, []string{"cannot be read: app.", "Delete it"}},
		"folders deeper than any walk": {func(t *testing.T, site *store.Site) { unreadable["too deep"](t, site, "app") },
			[]string{"cannot be read: app/d", "nested too deep"}},
		"a file deeper than an upload may be": {func(t *testing.T, site *store.Site) { deep(t, site, store.MaxFolderDepth+1) },
			[]string{fmt.Sprintf("more than %d folders", store.MaxFolderDepth), "d/f.txt"}},
		"a closed file": {func(t *testing.T, site *store.Site) {
			if os.Geteuid() == 0 {
				t.Skip("permission bits do not bind root")
			}
			if err := os.Chmod(filepath.Join(site.FilesDir(), "only-b.txt"), 0); err != nil {
				t.Fatal(err)
			}
		}, []string{"cannot be read", "only-b.txt"}},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			before := p.before(t)
			c.do(t, p.b)
			w := p.takeOver(t, withToken("sbp_owner"), nil)
			wantStatus(t, "take over", w, 409)
			got := errorOf(t, w)
			for _, part := range append(c.want, saysUnchanged) {
				if !strings.Contains(got, part) {
					t.Errorf("%q does not say %q", got, part)
				}
			}
			if len(got) > 700 {
				t.Errorf("the answer has %d characters", len(got))
			}
			p.reload(t)
			wantTree(t, "the site", treeOf(t, p.a), before.treeA)
			noStaging(t, p)
			if !p.a.Meta.Test.Running() {
				t.Error("the test ended")
			}
		})
	}
	t.Run("as deep as an upload may be", func(t *testing.T) {
		p, _ := takeOverPair(t)
		deep(t, p.b, store.MaxFolderDepth)
		wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	})
}

// Replacing all files is a way to get rid of a folder nobody can read, and a
// take-over replaces them all.
func TestATakeOverRemovesAClosedFolderOfTheSite(t *testing.T) {
	for name, do := range unreadable {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			do(t, p.a, "app")
			wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
			if _, err := os.Lstat(filepath.Join(p.a.FilesDir(), "app")); !os.IsNotExist(err) {
				t.Errorf("the folder is still there: %v", err)
			}
			wantTree(t, "the site", uploaded(treeOf(t, p.a)), uploaded(treeOf(t, p.b)))
		})
	}
}

// What a refused take-over names of a site is for those who may read it.
func TestARefusedTakeOverNamesNothingToAWriter(t *testing.T) {
	e := newEnv(t, nil)
	site := e.ownedSite(t, "", map[string]string{"index.html": "x"})
	for _, err := range []error{
		fmt.Errorf("%w: canary/folder", store.ErrUnreadable),
		fmt.Errorf("%w: canary/folder", store.ErrReadOnly),
		namesFile("The other site has a file that cannot be read%s. Delete it first.", "canary/file.txt"),
	} {
		full := e.api.notTakenOver(site, err)
		if !strings.Contains(full.Error(), canary) || !strings.Contains(full.Error(), saysUnchanged) {
			t.Errorf("who may read the site is told %q", full)
		}
		var detail *mcp.DetailError
		if !errors.As((mcpOps{a: e.api}).mcpError(full), &detail) {
			t.Errorf("%q has no brief form", full)
		} else if strings.Contains(detail.Brief, canary) || !strings.Contains(detail.Brief, saysUnchanged) {
			t.Errorf("who may not is told %q", detail.Brief)
		}
	}
}

// breakSwap makes the site's folder one that can be emptied and that no file
// can be moved into, as a disk that fails in the middle does, and returns what
// makes it whole again: another file system, which a rename does not reach.
func breakSwap(t *testing.T, site *store.Site) (repair func()) {
	t.Helper()
	other, err := os.MkdirTemp("/dev/shm", "sitebin-test-")
	if err != nil {
		t.Skip("no second file system here:", err)
	}
	t.Cleanup(func() { os.RemoveAll(other) })
	probe := filepath.Join(site.Dir(), "probe")
	if err := os.WriteFile(probe, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(probe)
	if err := os.Rename(probe, filepath.Join(other, "probe")); !errors.Is(err, syscall.EXDEV) {
		t.Skip("no second file system here:", err)
	}
	aside := site.FilesDir() + "-aside"
	if err := errors.Join(os.Rename(site.FilesDir(), aside), os.Symlink(other, site.FilesDir())); err != nil {
		t.Fatal(err)
	}
	return func() {
		t.Helper()
		if err := errors.Join(os.Remove(site.FilesDir()), os.Rename(aside, site.FilesDir())); err != nil {
			t.Fatal(err)
		}
	}
}

// A disk that fails while the files are swapped leaves the site incomplete.
// That is said, and the next take-over makes it whole.
func TestATakeOverThatBreaksDuringTheSwapIsRepairedByTheNextOne(t *testing.T) {
	p, _ := takeOverPair(t)
	before := p.before(t)
	var repair func()
	atStep(t, "checked", func() { repair = breakSwap(t, p.a) })
	w := p.takeOver(t, withToken("sbp_owner"), nil)
	wantStatus(t, "the broken one", w, 500)
	if got := errorOf(t, w); !strings.Contains(got, "incomplete") || !strings.Contains(got, "version B again") || strings.Contains(got, saysUnchanged) {
		t.Errorf("the answer is %s", got)
	}
	if p.reload(t); !p.a.Meta.Test.Running() {
		t.Error("the test ended")
	}
	if e := lastEntry(t, p.trail(t, p.a.ViewID)); e.Action != "replace" || !strings.Contains(e.Detail, "incomplete") {
		t.Errorf("the log says %+v", e)
	}
	repair()
	wantStatus(t, "the next one", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	before.wantTakenOver(t, p)
}
