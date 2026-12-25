package httpapi

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/fsx/fsxtest"
)

// Whoever follows the messages about a closed folder that is not Sitebin's own
// loses nothing: what cannot be done is refused with the folder's name.
func TestTheWaysOutOfAClosedFolderOfSomebodyElse(t *testing.T) {
	asRoot := fsxtest.AsUser(t)
	e := newEnv(t, nil)
	files := map[string]string{"about/index.html": "old", "index.html": "old", "zoo/index.html": "old"}
	c := e.createSite(t, nil, files)
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(site.ContentDir(), "data")
	t.Cleanup(func() { asRoot(func() { os.RemoveAll(dir) }) })
	asRoot(func() {
		if err := errors.Join(os.Mkdir(dir, 0o755), os.WriteFile(filepath.Join(dir, "f"), nil, 0o600), os.Chmod(dir, 0o700)); err != nil {
			t.Error(err)
		}
	})
	edit, pw := editIDFrom(t, c.EditURL), c.EditPassword
	for _, c := range []struct {
		what string
		w    *httptest.ResponseRecorder
		want string
	}{
		{"an upload", e.upload(t, edit, pw, "", map[string]string{"index.html": "new"}), "this folder cannot be read: data. "},
		{"a delete", e.call(t, "DELETE", "/api/sites/"+edit+"/files/data", pw, nil), "this folder cannot be changed: data" + readOnlyHelp},
		{"a replace", e.upload(t, edit, pw, "?replace=true", map[string]string{"index.html": "new"}), "this folder cannot be changed: data" + readOnlyHelp},
	} {
		if c.w.Code != 403 || !strings.Contains(c.w.Body.String(), c.want) {
			t.Errorf("%s = %d %s, want 403 and %q", c.what, c.w.Code, c.w.Body, c.want)
		}
	}
	for rel, want := range files {
		if b, err := os.ReadFile(filepath.Join(site.ContentDir(), filepath.FromSlash(rel))); string(b) != want {
			t.Errorf("%s holds %q, %v; want %q", rel, b, err, want)
		}
	}
}
