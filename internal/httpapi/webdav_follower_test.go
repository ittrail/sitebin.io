package httpapi

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/storetest"
)

// A mutating WebDAV request on a follower store is a 503 and writes nothing:
// no file, no provenance line, no expiry renewal, no regenerated viewer page.
func TestWebDAVWriteOnFollowerIsRefused(t *testing.T) {
	for _, mode := range []string{"webserver", "viewer"} {
		t.Run(mode, func(t *testing.T) {
			e := newEnv(t, nil)
			fields := map[string]string{"webdav": "true"}
			if mode == "viewer" {
				fields["mode"] = mode
			}
			c := e.createSite(t, fields, map[string]string{"index.html": "x"})
			edit := editIDFrom(t, c.EditURL)
			trailBefore := len(e.trail(t, c.ID))
			before := storetest.Take(t, e.st.Root(), storetest.Options{})

			e.st.SetFollower(true)
			for _, method := range []string{"PUT", "MKCOL", "DELETE"} {
				req := httptest.NewRequest(method, "/dav/"+edit+"/new.txt", strings.NewReader("x"))
				req.SetBasicAuth("u", c.EditPassword)
				if w := e.public(t, req); w.Code != 503 {
					t.Fatalf("%s on a follower: %d %s", method, w.Code, w.Body)
				}
			}
			if diff := storetest.Diff(before, storetest.Take(t, e.st.Root(), storetest.Options{})); len(diff) != 0 {
				t.Fatalf("a follower's WebDAV write changed the tree:\n%s", strings.Join(diff, "\n"))
			}
			if n := len(e.trail(t, c.ID)); n != trailBefore {
				t.Fatalf("provenance grew from %d to %d", trailBefore, n)
			}
		})
	}
}
