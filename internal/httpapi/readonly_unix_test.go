//go:build unix

package httpapi

import (
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/store"
)

// closedSite makes a site whose app left a folder, app/cache, with these
// permissions and a file in it.
func closedSite(t *testing.T, e *env, mode fs.FileMode) (site *store.Site, edit, pw, dir string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("permission bits do not bind root")
	}
	c := e.createSite(t, nil, map[string]string{"index.html": "x", "app/index.js": "ok", "app/cache/f.txt": "old", "app/cache/g.txt": "g"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	dir = filepath.Join(site.ContentDir(), "app", "cache")
	if err := os.Chmod(dir, mode); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o755) })
	return site, editIDFrom(t, c.EditURL), c.EditPassword, dir
}

// An atomic upload through a link an app made gets one answer, whatever the
// link leads to outside the site.
func TestAnAtomicUploadThroughALinkSaysNothingAboutItsTarget(t *testing.T) {
	e := newEnv(t, nil)
	other := e.createSite(t, nil, map[string]string{"there/index.html": "theirs"})
	theirs, err := e.st.ByViewID(other.ID)
	if err != nil {
		t.Fatal(err)
	}
	c := e.createSite(t, nil, map[string]string{"app/index.js": "ok"})
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(site.ContentDir(), "app", "probe")
	for _, to := range []string{"there", "missing"} {
		os.Remove(link)
		if err := os.Symlink(filepath.Join(theirs.ContentDir(), to), link); err != nil {
			t.Fatal(err)
		}
		w := e.upload(t, editIDFrom(t, c.EditURL), c.EditPassword, "?atomic=true", map[string]string{"app/probe/x": "new"})
		if w.Code != 400 || !strings.Contains(w.Body.String(), `"invalid file path"`) {
			t.Errorf("a link to %s: %d %s, want the same 400", to, w.Code, w.Body)
		}
	}
}

// Files in a folder an app left read-only are changed as any other.
func TestChangesInAReadOnlyFolderOverTheAPI(t *testing.T) {
	e := newEnv(t, nil)
	_, edit, pw, dir := closedSite(t, e, 0o555)
	for what, w := range map[string]*httptest.ResponseRecorder{
		"a delete":         e.call(t, "DELETE", "/api/sites/"+edit+"/files/app/cache/f.txt", pw, nil),
		"an upload":        e.upload(t, edit, pw, "", map[string]string{"app/cache/new.txt": "new"}),
		"an atomic upload": e.upload(t, edit, pw, "?atomic=true", map[string]string{"app/cache/sub/new.txt": "new"}),
	} {
		if w.Code != 200 {
			t.Errorf("%s = %d %s", what, w.Code, w.Body)
		}
	}
	for rel, want := range map[string]bool{"f.txt": false, "g.txt": true, "new.txt": true, "sub/new.txt": true} {
		if _, err := os.Lstat(filepath.Join(dir, rel)); (err == nil) != want {
			t.Errorf("%s: %v, want it there: %v", rel, err, want)
		}
	}
	if fi, err := os.Lstat(dir); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("the folder is %v, %v; want it read-only as before", fi, err)
	}
}
