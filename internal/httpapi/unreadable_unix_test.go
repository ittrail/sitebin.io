//go:build unix

package httpapi

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// unreadable puts something in a site's files that no walk gets through: a
// folder nested too deep, or one that is closed, which binds no root.
var unreadable = map[string]func(t *testing.T, site *store.Site, name string){
	"too deep": func(t *testing.T, site *store.Site, name string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Join(site.ContentDir(), name, strings.Repeat("d/", fsx.MaxDepth+1)), 0o755); err != nil {
			t.Fatal(err)
		}
	},
	"closed": func(t *testing.T, site *store.Site, name string) {
		t.Helper()
		if os.Geteuid() == 0 {
			t.Skip("permission bits do not bind root")
		}
		p := filepath.Join(site.ContentDir(), name)
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(p, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Chmod(p, 0o755) })
	},
}

// What cannot be counted refuses many writes. A connection that may not read
// is told so without the folder's name, whichever tool it calls; any other is
// told the name.
func TestWriteOnlyConnectionIsNotToldAnUnreadableFolder(t *testing.T) {
	for how, put := range unreadable {
		for bearer, named := range map[string]bool{"jwt-wo": false, "jwt-rw": true, "sbp_tok": true} {
			t.Run(how+" "+bearer, func(t *testing.T) {
				e := writeOnlyEnv(t)
				site, key := canarySite(t, e)
				if err := e.st.AddDomain(site, "own.example.com"); err != nil {
					t.Fatal(err)
				}
				put(t, site, "canary-shut")
				cs := mcpClient(t, e, bearerHeader(bearer))
				refused := 0
				for _, c := range writeToolCalls(key) {
					c.args["edit_id"] = site.EditID
					res := mcpCall(t, cs, c.tool, c.args)
					if !named && strings.Contains(wholeAnswer(t, res), canary) {
						t.Errorf("%s %v told a write-only connection about the site:\n%s", c.tool, c.args, wholeAnswer(t, res))
					}
					if got := mcpText(res); res.IsError && strings.Contains(got, msgFolderUnreadable) {
						refused++
						if strings.Contains(got, "canary-shut") != named || !strings.HasSuffix(got, unreadableWaysMCP) ||
							strings.Contains(got, "delete_file") != (named && how == "closed") {
							t.Errorf("%s: %s", c.tool, got)
						}
					}
				}
				if refused == 0 {
					t.Error("no call was refused for the folder")
				}
			})
		}
	}
}

// The same for a site that cannot leave container mode, because what its app
// made cannot be cleaned.
func TestWriteOnlyConnectionIsNotToldWhyASiteCannotLeaveContainerMode(t *testing.T) {
	for bearer, named := range map[string]bool{"jwt-wo": false, "jwt-rw": true} {
		t.Run(bearer, func(t *testing.T) {
			ext.Register(containerProvider{fakeProvider: writeOnlyProvider(), rt: &fakeRuntime{}})
			t.Cleanup(ext.Reset)
			e := newEnv(t, oauthEnv())
			app := e.ownedSite(t, "acct-1", nil)
			if err := e.st.Update(app, func(m *store.Meta) error {
				m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{Enabled: true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			unreadable["too deep"](t, app, "canary-shut")
			res := mcpCall(t, mcpClient(t, e, bearerHeader(bearer)), "update_site",
				map[string]any{"edit_id": app.EditID, "settings": map[string]any{"mode": "webserver"}})
			if got := mcpText(res); !res.IsError || !strings.HasSuffix(got, unreadableWaysMCP) || strings.Contains(got, "canary-shut") != named {
				t.Errorf("error=%v %s", res.IsError, got)
			}
		})
	}
}

// Nor is its upload token, on either of its surfaces; a replacement removes
// the folder and says nothing of it.
func TestWriteOnlyUploadTokenIsNotToldAnUnreadableFolder(t *testing.T) {
	for how, put := range unreadable {
		for bearerName, named := range map[string]bool{"jwt-wo": false, "jwt-rw": true, "sbp_tok": true} {
			t.Run(how+" "+bearerName, func(t *testing.T) {
				e := writeOnlyEnv(t)
				site := e.ownedSite(t, "acct-1", map[string]string{"index.html": "x"})
				tok := uploadTokenThrough(t, e, bearerName, site.EditID)
				put(t, site, "canary-shut")
				reqs := uploadSurfaces(t, site.EditID, "own.txt", "own")
				for _, what := range []string{"PUT", "POST ", "POST atomic=true", "POST replace=true"} {
					w := e.public(t, bearer(reqs[what], tok))
					if what == "POST replace=true" {
						if w.Code != 200 || strings.Contains(w.Body.String(), canary) {
							t.Errorf("%s = %d %s", what, w.Code, w.Body)
						}
						continue
					}
					got := errorText(t, w)
					if w.Code != 403 || strings.Contains(got, "canary-shut") != named || !named && got != msgFolderUnreadable {
						t.Errorf("%s = %d %s", what, w.Code, got)
					}
				}
			})
		}
	}
}

// A MOVE further down, or a COPY, of a folder with such a one in it is
// refused before anything is changed.
func TestWebDAVMovesNothingItCannotMeasure(t *testing.T) {
	e := newEnv(t, nil)
	site, dir, base, pw := davSite(t, e)
	if err := e.st.SaveFile(site, "deep/keep.txt", strings.NewReader("mine")); err != nil {
		t.Fatal(err)
	}
	unreadable["closed"](t, site, "app/shut")
	for method, to := range map[string]string{"MOVE": "deep/there", "COPY": "deep"} {
		req := httptest.NewRequest(method, base+"app", nil)
		req.Header.Set("Destination", base+to)
		req.SetBasicAuth("sitebin", pw)
		if w := e.public(t, req); w.Code != 403 || !strings.Contains(errorText(t, w), "app/shut") {
			t.Errorf("%s = %d %s", method, w.Code, w.Body)
		}
		if b, err := os.ReadFile(filepath.Join(dir, "deep", "keep.txt")); string(b) != "mine" {
			t.Errorf("%s removed what was there: %v", method, err)
		}
	}
	// To a place that is no deeper it goes as ever.
	req := httptest.NewRequest("MOVE", base+"app", nil)
	req.Header.Set("Destination", base+"moved")
	req.SetBasicAuth("sitebin", pw)
	if w := e.public(t, req); w.Code != 201 {
		t.Errorf("MOVE beside it = %d %s", w.Code, w.Body)
	}
	os.Chmod(filepath.Join(dir, "moved", "shut"), 0o755)
}

// A report the readable files do not bear out reaches the operator with the
// word that there was more to read.
func TestTripwireSaysWhatItCouldNotRead(t *testing.T) {
	e, _, rs := abuseEnv(t, false)
	id, _, _ := cleanSite(t, e, nil)
	site, err := e.st.ByViewID(id)
	if err != nil {
		t.Fatal(err)
	}
	unreadable["too deep"](t, site, "aaa")
	var digest func()
	e.api.alerts.after = func(_ time.Duration, f func()) { digest = f }
	host := id + ".sitebin.example"
	cspReportFor(t, e, host, "https://api.telegram.org/bot1/sendMessage", "http://"+host+"/")
	if digest == nil {
		t.Fatal("the unverified report did not reach the digest")
	}
	digest()
	e.api.alerts.wg.Wait()
	if txt := mailText(t, rs.last(t)); !strings.Contains(txt, "the site could not be read completely") {
		t.Errorf("digest:\n%s", txt)
	}
	al := e.api.scanAlert(store.ScanEvent{ViewID: id, Source: store.FindingCSP, Decision: store.DecisionUnverified, Unread: "this folder cannot be read: a\nb"})
	if !strings.Contains(al.body, "could not be read completely") || !strings.Contains(al.body, `a\nb`) {
		t.Errorf("alert:\n%s", al.body)
	}
	// What can be read counts all the same.
	if err := os.WriteFile(filepath.Join(site.ContentDir(), "bug.html"), []byte(kitHTML), 0o644); err != nil {
		t.Fatal(err)
	}
	e.api.csp.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	cspReportFor(t, e, host, "https://api.telegram.org/bot1/sendMessage", "http://"+host+"/bug.html")
	if site, _ := e.st.ByViewID(id); site.Meta.Locked == nil {
		t.Error("the site is not held")
	}
}
