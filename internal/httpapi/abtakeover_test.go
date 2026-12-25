package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/abtest"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/snapshots"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Ending a test with version B: its files and what belongs to them replace the
// site's own. Whatever goes wrong before that changes nothing, and what goes
// wrong after it can be finished by asking again.

// takeOverPair are two sites of acct-1 with a test between them. Their files
// have different names too, not only different words in them.
func takeOverPair(t *testing.T) (*abPair, *sharingFake) {
	t.Helper()
	p, f := abAccounts(t)
	saveFiles(t, p.env, p.a, map[string]string{"only-a.txt": "a", "a/deep/page.html": "a"})
	saveFiles(t, p.env, p.b, map[string]string{"only-b.txt": "b", "b/deep/page.html": "b"})
	p.startIt(t)
	return p, f
}

func (p *abPair) startIt(t *testing.T) {
	t.Helper()
	w := p.testCall(t, withToken("sbp_owner"), "POST", p.editA, "", p.startBody(nil))
	if w.Code != 200 {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	p.reload(t)
}

// takeOver ends the test with version B, more being further fields.
func (p *abPair) takeOver(t *testing.T, as abCaller, more map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body := map[string]any{"use": "b"}
	maps.Copy(body, more)
	return p.testCall(t, as, "POST", p.editA, "/end", body)
}

// treeOf is everything in the site's folder of files, markers and links
// included, as path and content. A folder is there when it is empty.
func treeOf(t *testing.T, site *store.Site) map[string]string {
	t.Helper()
	out, root := map[string]string{}, site.FilesDir()
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		switch {
		case d.IsDir():
			if in, err := os.ReadDir(p); err != nil || len(in) > 0 {
				return err
			}
			out[rel+"/"] = ""
		case d.Type()&fs.ModeSymlink != 0:
			to, err := os.Readlink(p)
			out[rel] = "link to " + to
			return err
		default:
			b, err := os.ReadFile(p)
			out[rel] = string(b)
			return err
		}
		return nil
	})
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	return out
}

// uploaded are the tree's files without Sitebin's markers.
func uploaded(tree map[string]string) map[string]string {
	out := maps.Clone(tree)
	maps.DeleteFunc(out, func(name, _ string) bool { return snapshots.IsMarker(strings.TrimSuffix(name, "/")) })
	return out
}

func wantTree(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("%s: the files are %v, want %v", what, slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(want)))
		for name, body := range want {
			if b, ok := got[name]; ok && b != body {
				t.Errorf("%s: %s holds %.60q, want %.60q", what, name, b, body)
			}
		}
	}
}

// metaMap is the site's meta.json as it is stored.
func metaMap(t *testing.T, m store.Meta) map[string]any {
	t.Helper()
	b, err := store.EncodeMeta(m)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// wantMeta compares two metas field by field, but for the time of the last
// change and the fields named.
func wantMeta(t *testing.T, what string, got, want store.Meta, but ...string) {
	t.Helper()
	g, w := metaMap(t, got), metaMap(t, want)
	for _, name := range append(but, "updated_at") {
		delete(g, name)
		delete(w, name)
	}
	for name := range w {
		if !reflect.DeepEqual(g[name], w[name]) {
			t.Errorf("%s: %s is %v, want %v", what, name, g[name], w[name])
		}
	}
	for name := range g {
		if _, ok := w[name]; !ok {
			t.Errorf("%s: %s is new: %v", what, name, g[name])
		}
	}
}

// noStaging checks that nothing of a staged copy is left on the disk.
func noStaging(t *testing.T, p *abPair) {
	t.Helper()
	for _, pattern := range []string{filepath.Join(p.cfg.DataDir, "tmp", "*"), filepath.Join(p.a.Dir(), ".replace*"), filepath.Join(p.b.Dir(), ".replace*")} {
		if left, _ := filepath.Glob(pattern); len(left) > 0 {
			t.Errorf("left behind: %v", left)
		}
	}
}

// pairBefore are the two sites as they were before a take-over.
type pairBefore struct {
	metaA, metaB store.Meta
	treeA, treeB map[string]string
}

func (p *abPair) before(t *testing.T) pairBefore {
	t.Helper()
	p.reload(t)
	return pairBefore{p.a.Meta, p.b.Meta, treeOf(t, p.a), treeOf(t, p.b)}
}

// wantUntouched: the files of both sites, the test, and the settings of the
// site a take-over could have changed.
func (b pairBefore) wantUntouched(t *testing.T, what string, p *abPair) {
	t.Helper()
	p.reload(t)
	wantTree(t, what+", the site", treeOf(t, p.a), b.treeA)
	wantTree(t, what+", the other site", treeOf(t, p.b), b.treeB)
	wantMeta(t, what+", the site", p.a.Meta, b.metaA)
	wantMeta(t, what+", the other site", p.b.Meta, b.metaB)
	noStaging(t, p)
}

// wantTakenOver: the site has the other one's files and what belongs to them,
// and its own of everything else.
func (b pairBefore) wantTakenOver(t *testing.T, p *abPair) {
	t.Helper()
	p.reload(t)
	want := uploaded(b.treeB)
	want[store.TrustedMarker] = ""
	if b.metaB.SPAFallback {
		want[store.SPAMarker] = ""
	}
	wantTree(t, "the site", treeOf(t, p.a), want)
	wantTree(t, "the other site", treeOf(t, p.b), b.treeB)

	meta := b.metaA
	meta.SPAFallback, meta.NotFoundPage = b.metaB.SPAFallback, b.metaB.NotFoundPage
	meta.Cache, meta.CacheRules = b.metaB.Cache, b.metaB.CacheRules
	wantMeta(t, "the site", p.a.Meta, meta, "test")
	if got := p.a.Meta.Test; got == nil || got.Running() || got.Outcome != "b" || got.Ending != "" || got.ID != b.metaA.Test.ID {
		t.Errorf("the test is %+v", got)
	}
	meta = b.metaB
	meta.TestOf = ""
	wantMeta(t, "the other site", p.b.Meta, meta)
	noStaging(t, p)
}

// fakeAgent answers for the snapshots agent.
type fakeAgent struct {
	calls atomic.Int32
	fail  atomic.Bool
	// during runs while the snapshot is taken, which can be minutes.
	during func()
}

func attachAgent(t *testing.T, e *env) *fakeAgent {
	t.Helper()
	ag := &fakeAgent{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/backup-now" {
			t.Errorf("the agent is asked %s %s", r.Method, r.URL)
		}
		ag.calls.Add(1)
		if ag.during != nil {
			ag.during()
		}
		if ag.fail.Load() {
			http.Error(w, `{"error":"the snapshot could not be taken"}`, 502)
			return
		}
		json.NewEncoder(w).Encode(snapshots.Snapshot{ID: "hourly-now", At: time.Now().UTC(), Kind: "hourly"})
	}))
	t.Cleanup(srv.Close)
	e.api.snap = snapshots.NewClientURL(srv.URL, srv.Client())
	return ag
}

// atStep runs do once when a take-over comes to step.
func atStep(t *testing.T, step string, do func()) {
	t.Helper()
	setting(t, &takeOverStep, func(at string) {
		if at == step && do != nil {
			once := do
			do = nil
			once()
		}
	})
}

const (
	// takenOver starts the text of every answer that comes once the files are in.
	takenOver = "Version B's files are on this site now"
	// saysUnchanged is in every other one that is about the take-over.
	saysUnchanged = "This take-over changed nothing"
)

// errorOf is the sentence of a refusal.
func errorOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var got struct{ Error string }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("%v in %s", err, w.Body)
	}
	return got.Error
}

// slowUpload uploads a page and a film to a site through the API, and stops in
// the middle of the film. The function it returns lets the rest arrive, which
// it does by itself when nobody asks: whoever waits for the upload fails then,
// and does not hang.
func slowUpload(t *testing.T, p *abPair, editID string, site *store.Site) (finish func()) {
	t.Helper()
	body, in := io.Pipe()
	form, done := multipart.NewWriter(in), make(chan *httptest.ResponseRecorder, 1)
	go func() {
		req := httptest.NewRequest("POST", "/api/sites/"+editID+"/files", body)
		req.Header.Set("Content-Type", form.FormDataContentType())
		done <- p.public(t, withToken("sbp_owner")(req))
	}()
	send := func(name, content string) io.Writer {
		part, err := form.CreatePart(textproto.MIMEHeader{"Content-Disposition": {`form-data; name="files"; filename="` + name + `"`}})
		if err == nil {
			_, err = io.WriteString(part, content)
		}
		if err != nil {
			t.Error(err)
		}
		return part
	}
	send("index.html", "new")
	film := send("movie.mp4", "first half")
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
		if page, _ := os.ReadFile(filepath.Join(site.FilesDir(), "index.html")); string(page) == "new" {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the page never arrived")
		}
	}
	rest := sync.OnceFunc(func() {
		_, err := io.WriteString(film, ", second half")
		if err := errors.Join(err, form.Close(), in.Close()); err != nil {
			t.Error(err)
		}
	})
	tooLong := time.AfterFunc(20*time.Second, func() {
		t.Error("somebody waited for the upload to end")
		rest()
	})
	return func() {
		t.Helper()
		tooLong.Stop()
		rest()
		wantStatus(t, "the upload", <-done, 200)
	}
}

func TestATakeOverEndsTheTestWithTheOtherSitesFiles(t *testing.T) {
	appOf := func(m *store.Meta) {
		m.SPAFallback, m.NotFoundPage, m.Cache = true, "", store.CacheYear
		m.CacheRules = []store.CacheRule{{Pattern: "*.css", Cache: store.CacheImmutable}, {Pattern: "docs/*", Cache: ""}}
	}
	plain := func(m *store.Meta) {
		m.SPAFallback, m.NotFoundPage, m.Cache, m.CacheRules = false, "about.html", "", nil
	}
	for name, c := range map[string]struct{ a, b func(*store.Meta) }{
		"from a plain site to an app": {plain, appOf},
		"from an app to a plain site": {appOf, plain},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			// Everything the site has of its own, so that it can be missed.
			if err := p.st.AddDomain(p.a, "shop.example.com"); err != nil {
				t.Fatal(err)
			}
			if _, err := p.st.AddForm(p.a, store.Form{Name: "Contact", Recipient: "office@example.com"}, 10); err != nil {
				t.Fatal(err)
			}
			for _, site := range []*store.Site{p.a, p.b} {
				shareWith(t, p.env, site.ViewID, store.SiteAdmin{Account: "acct-2"})
				if err := os.MkdirAll(site.GitDir(), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(site.GitDir(), "HEAD"), []byte("ref of "+site.ViewID), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.Name, m.Tags = "Shop", []string{"live"}; c.a(m) })
			editMeta(t, p.env, p.b, c.b)
			for _, site := range []*store.Site{p.a, p.b} {
				if site.Meta.SPAFallback {
					if err := p.st.WriteSPAMarker(site); err != nil {
						t.Fatal(err)
					}
				}
			}
			before := p.before(t)

			w := p.takeOver(t, withToken("sbp_owner"), nil)
			var got abAnswer
			decodeInto(t, w, &got)
			if got.Test == nil || got.Test.State != "ended" || got.Test.Outcome != "b" || got.Test.EndedAt == nil {
				t.Errorf("the answer is %s", w.Body)
			}
			before.wantTakenOver(t, p)
			for _, site := range []*store.Site{p.a, p.b} {
				if b, _ := os.ReadFile(filepath.Join(site.GitDir(), "HEAD")); string(b) != "ref of "+site.ViewID {
					t.Errorf("the repository's HEAD is %q", b)
				}
			}
			e := lastEntry(t, p.trail(t, p.a.ViewID))
			if e.Action != provenance.ActionTestEnd || e.Detail != "b" || e.Files != len(uploaded(before.treeB)) || e.Account != "acct-1" {
				t.Errorf("the log says %+v", e)
			}
			// What the visitors get.
			if w := visitAs(t, p.env, visitorA, "shop.example.com", "/only-b.txt", nil); w.Code != 200 || strings.Contains(w.Header().Get("X-Sitebin-Cache"), "immutable") {
				t.Errorf("a visitor gets %d %v", w.Code, w.Header())
			}
			// A new test can start at once.
			p.startIt(t)
		})
	}
}

// Whoever takes over manages both sites: the one whose files go, and the one
// whose files are copied.
func TestWhoMayTakeOver(t *testing.T) {
	both := []string{"a", "b"}
	owner := func(*abPair) abCaller { return withToken("sbp_owner") }
	admin := func(*abPair) abCaller { return withToken("sbp_admin") }
	password := func(p *abPair) abCaller { return withPassword(p.pwA) }
	for name, c := range map[string]struct {
		code   int
		as     func(p *abPair) abCaller
		shared []string // the sites acct-2 is an admin of
		pw     func(p *abPair) string
	}{
		"the owner":                    {200, owner, nil, nil},
		"the owner signed in":          {200, func(*abPair) abCaller { return withSession("owner-cookie") }, nil, nil},
		"an admin of both":             {200, admin, both, nil},
		"an admin of the site alone":   {403, admin, both[:1], nil},
		"an admin of the other alone":  {401, admin, both[1:], nil},
		"a stranger":                   {401, func(*abPair) abCaller { return withToken("sbp_other") }, both, nil},
		"the password alone":           {403, password, nil, nil},
		"both passwords":               {200, password, nil, func(p *abPair) string { return p.pwB }},
		"the password and a wrong one": {403, password, nil, func(p *abPair) string { return p.pwA }},
		"an admin of the site alone with the other's password": {403, admin, both[:1], func(p *abPair) string { return p.pwB }},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			ag := attachAgent(t, p.env)
			for _, s := range c.shared {
				shareWith(t, p.env, map[string]string{"a": p.a.ViewID, "b": p.b.ViewID}[s], store.SiteAdmin{Account: "acct-2"})
			}
			before, more := p.before(t), map[string]any{}
			if c.pw != nil {
				more["password"] = c.pw(p)
			}
			w := p.takeOver(t, c.as(p), more)
			wantStatus(t, "take over", w, c.code)
			if c.code == 200 {
				before.wantTakenOver(t, p)
				return
			}
			before.wantUntouched(t, "refused", p)
			if ag.calls.Load() != 0 {
				t.Error("a snapshot was taken for somebody who may not take over")
			}
			if strings.Contains(w.Body.String(), abNameB) {
				t.Errorf("a refusal names the other site: %s", w.Body)
			}
		})
	}
}

// A take-over lasts as long as its snapshot and its copy. Whatever happens to
// the two sites or to the caller's rights in the meantime is seen under the
// site's lock: before the files are swapped nothing changes, and what happens
// to the other site while they are does not let the test end.
func TestATakeOverAsksAgainUnderTheLock(t *testing.T) {
	owner := func(*abPair) abCaller { return withToken("sbp_owner") }
	admin := func(*abPair) abCaller { return withToken("sbp_admin") }
	password := func(p *abPair) abCaller { return withPassword(p.pwA) }
	give := func(t *testing.T, p *abPair, site *store.Site) {
		if _, err := p.st.TransferOwner(site, "acct-1", "acct-3", nil, nil); err != nil {
			t.Error(err)
		}
	}
	type change = func(t *testing.T, p *abPair, site *store.Site)
	for name, c := range map[string]struct {
		as         func(*abPair) abCaller
		do         change
		codeA      int // the answer when it happens to the site
		codeB      int // and to the other one
		textA      string
		textB      string
		gone, over bool // the site is deleted, or its test ended
	}{
		"it is locked": {as: owner, do: func(t *testing.T, p *abPair, site *store.Site) {
			if _, err := p.st.SetLock(site, &store.SiteLock{By: store.LockByAdmin}); err != nil {
				t.Error(err)
			}
		}, codeA: 403, codeB: 409, textA: "locked", textB: "The other site is locked."},
		"it changes hands": {as: owner, do: give, codeA: 409, codeB: 409, textA: "changed hands", textB: "belong to different owners"},
		"it changes hands and comes back": {as: owner, do: func(t *testing.T, p *abPair, site *store.Site) {
			give(t, p, site)
			if _, err := p.st.TransferOwner(site, "acct-3", "acct-1", nil, nil); err != nil {
				t.Error(err)
			}
		}, codeA: 409, codeB: 409, textA: "changed hands", textB: "The other site has just changed hands"},
		"the share ends": {as: admin, do: func(t *testing.T, p *abPair, site *store.Site) {
			shareWith(t, p.env, site.ViewID, store.SiteAdmin{Account: "acct-3"})
		}, codeA: 409, codeB: 409, textA: "no longer manage this site", textB: "no longer manage the other site"},
		"the edit password changes": {as: password, do: func(t *testing.T, p *abPair, site *store.Site) {
			editMeta(t, p.env, site, func(m *store.Meta) { m.EditPasswordHash = "other" })
		}, codeA: 409, codeB: 409, textA: "no longer manage this site", textB: "no longer manage the other site"},
		"it becomes a container": {as: owner, do: func(t *testing.T, p *abPair, site *store.Site) {
			editMeta(t, p.env, site, func(m *store.Meta) { m.Mode = store.ModeContainer })
		}, codeA: 409, codeB: 409, textA: "container", textB: "container"},
		"it is deleted": {as: owner, do: func(t *testing.T, p *abPair, site *store.Site) {
			if err := p.st.Delete(site); err != nil {
				t.Error(err)
			}
		}, codeA: 404, codeB: 409, textB: "The other site was deleted.", gone: true},
		"the test ends": {as: owner, do: func(t *testing.T, p *abPair, _ *store.Site) {
			if err := p.st.EndTest(p.a, p.a.Meta.Test.ID, "a", nil); err != nil {
				t.Error(err)
			}
		}, codeA: 409, textA: "", over: true},
		"the test ends and another one starts": {as: owner, do: func(t *testing.T, p *abPair, _ *store.Site) {
			next := *p.a.Meta.Test
			next.ID = abTestID
			if err := p.st.EndTest(p.a, p.a.Meta.Test.ID, "a", nil); err != nil {
				t.Error(err)
			}
			if err := p.st.StartTest(p.a, p.b, next, nil); err != nil {
				t.Error(err)
			}
		}, codeA: 409, textA: ""},
	} {
		for _, when := range []string{"during the snapshot", "copied", "committed"} {
			for _, onB := range []bool{false, true} {
				// Nothing happens to the site itself once the files go in
				// (TestNothingComesBetweenTheFilesAndTheEnd).
				if onB && c.codeB == 0 || !onB && when == "committed" {
					continue
				}
				t.Run(fmt.Sprintf("%s - %s - the other site %v", name, when, onB), func(t *testing.T) {
					p, _ := takeOverPair(t)
					ag := attachAgent(t, p.env)
					for _, site := range []*store.Site{p.a, p.b} {
						shareWith(t, p.env, site.ViewID, store.SiteAdmin{Account: "acct-2"}, store.SiteAdmin{Account: "acct-3"})
					}
					editMeta(t, p.env, p.b, func(m *store.Meta) { m.NotFoundPage, m.Cache = "about.html", store.CacheYear })
					before := p.before(t)
					it, code, text, happened := p.a, c.codeA, c.textA, false
					if onB {
						it, code, text = p.b, c.codeB, c.textB
					}
					do := func() { happened = true; c.do(t, p, it) }
					if when == "during the snapshot" {
						ag.during = do
						atStep(t, "copied", func() { t.Error("a site the caller has lost was copied") })
					} else {
						atStep(t, when, do)
					}

					w := p.takeOver(t, c.as(p), map[string]any{"password": p.pwB})
					if !happened {
						t.Fatal("the change never happened")
					}
					wantStatus(t, "take over", w, code)
					var got struct{ Error string }
					json.Unmarshal(w.Body.Bytes(), &got)
					late := when == "committed" && code != 404
					if !strings.Contains(got.Error, text) || strings.Contains(got.Error, takenOver) != late || strings.Contains(got.Error, abNameB) {
						t.Errorf("the answer is %s, want %q in it", w.Body, text)
					}

					noStaging(t, p)
					a, err := p.st.ByViewID(p.a.ViewID)
					if c.gone && !onB {
						if !errors.Is(err, store.ErrNotFound) {
							t.Errorf("the deleted site is back: %v", err)
						}
						return
					}
					if err != nil {
						t.Fatal(err)
					}
					if a.Meta.Test.Running() == c.over || a.Meta.Test.Outcome == "b" {
						t.Errorf("the test is %+v", a.Meta.Test)
					}
					if a.Meta.NotFoundPage != "" || a.Meta.Cache != "" {
						t.Errorf("the settings were taken over: %q %q", a.Meta.NotFoundPage, a.Meta.Cache)
					}
					want := before.treeA
					if when == "committed" {
						want = maps.Clone(before.treeB)
						if e := lastEntry(t, p.trail(t, a.ViewID)); e.Action != provenance.ActionReplace || e.Files != len(uploaded(want)) {
							t.Errorf("the log says %+v about the files that are new", e)
						}
					}
					wantTree(t, "the site", treeOf(t, a), want)
					if b, err := p.st.ByViewID(p.b.ViewID); err == nil {
						wantTree(t, "the other site", treeOf(t, b), before.treeB)
					}
				})
			}
		}
	}
}

// What keeps the files out keeps everything as it was.
func TestARefusedTakeOverChangesNothing(t *testing.T) {
	bytesOf := func(tree map[string]string) (n int64) {
		for _, body := range uploaded(tree) {
			n += int64(len(body))
		}
		return n
	}
	for name, c := range map[string]struct {
		do        func(t *testing.T, p *abPair, ag *fakeAgent, was pairBefore)
		code      int
		text      string
		snapshots int32
	}{
		"more bytes than the site may have": {func(t *testing.T, p *abPair, _ *fakeAgent, was pairBefore) {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.QuotaBytes = bytesOf(was.treeB) - 1 })
		}, 413, "larger", 1},
		"more bytes than the repository leaves": {func(t *testing.T, p *abPair, _ *fakeAgent, was pairBefore) {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.QuotaBytes = bytesOf(was.treeB) + 5 })
			if err := os.MkdirAll(p.a.GitDir(), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(p.a.GitDir(), "HEAD"), []byte("123456"), 0o644); err != nil {
				t.Fatal(err)
			}
		}, 413, "larger", 1},
		"more files than the site may have": {func(t *testing.T, p *abPair, _ *fakeAgent, was pairBefore) {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.QuotaFiles = len(uploaded(was.treeB)) - 1 })
		}, 413, "more files", 1},
		"more bytes than the account has": {func(t *testing.T, p *abPair, _ *fakeAgent, was pairBefore) {
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.QuotaAccountBytes = 2*bytesOf(was.treeB) - 1 })
		}, 413, "plan allows", 1},
		"the snapshot fails": {func(_ *testing.T, _ *abPair, ag *fakeAgent, _ pairBefore) { ag.fail.Store(true) }, 503, "snapshot", 1},
		"the other site has no start page": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) {
			removeFiles(t, p.b, "index.html")
		}, 409, "no start page", 0},
		"the other site has no files": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) { removeFiles(t, p.b, ".") }, 409, "no start page", 0},
		// Its files are shown to nobody, and taken over they would be to everybody.
		"the other site is closed to visitors": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) {
			closeSite(t, p.env, p.b.ViewID)
		}, 409, "closed to visitors", 0},
		"the other site is closed during the snapshot": {func(t *testing.T, p *abPair, ag *fakeAgent, _ pairBefore) {
			ag.during = func() { closeSite(t, p.env, p.b.ViewID) }
		}, 409, "closed to visitors", 1},
		"the other site is deleted, not whole": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) {
			unfinished(t, p.env, p.b.ViewID)
		}, 409, "was deleted", 0},
		"the other site loses its files during the snapshot": {func(t *testing.T, p *abPair, ag *fakeAgent, _ pairBefore) {
			ag.during = func() {
				if err := p.st.ClearFiles(p.b); err != nil {
					t.Error(err)
				}
			}
		}, 409, "no start page", 1},
		"the other site gets a file meanwhile": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) {
			atStep(t, "copied", func() { saveFiles(t, p.env, p.b, map[string]string{"late.html": "b"}) })
		}, 409, "changed", 1},
		"the other site's page is written again meanwhile": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) {
			atStep(t, "copied", func() { saveFiles(t, p.env, p.b, map[string]string{"index.html": "c"}) })
		}, 409, "changed", 1},
		"the other site loses a file meanwhile": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) {
			atStep(t, "copied", func() { removeFiles(t, p.b, "about.html") })
		}, 409, "changed", 1},
		"the server stops taking writes": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) {
			atStep(t, "copied", func() { p.st.SetFollower(true) })
		}, 503, "", 1},
		"the site's finding cannot be noted": {func(t *testing.T, p *abPair, _ *fakeAgent, _ pairBefore) {
			saveFiles(t, p.env, p.b, map[string]string{"index.html": kitHTML}) // trusted: noted, not held
			block := filepath.Join(p.a.Dir(), "meta.json.tmp")
			atStep(t, "checked", func() {
				if err := os.Mkdir(block, 0o755); err != nil {
					t.Error(err)
				}
			})
			t.Cleanup(func() { os.Remove(block) })
		}, 500, saysUnchanged, 1},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			ag := attachAgent(t, p.env)
			c.do(t, p, ag, p.before(t))
			before := p.before(t)
			othersChange := ag.during != nil || strings.Contains(name, "meanwhile")
			w := p.takeOver(t, withToken("sbp_owner"), nil)
			wantStatus(t, "take over", w, c.code)
			var got struct{ Error string }
			json.Unmarshal(w.Body.Bytes(), &got)
			if !strings.Contains(got.Error, c.text) || strings.Contains(got.Error, takenOver) || strings.Contains(got.Error, "incomplete") {
				t.Errorf("the answer is %s, want %q in it", w.Body, c.text)
			}
			if again := w.Header().Get("Retry-After") != ""; again != (c.text == "changed" || c.code == 503 && c.text == "") {
				t.Errorf("the answer says to try again: %v", again)
			}
			if got := ag.calls.Load(); got != c.snapshots {
				t.Errorf("%d snapshots, want %d", got, c.snapshots)
			}
			if othersChange {
				now := p.before(t)
				before.treeB, before.metaB = now.treeB, now.metaB
			}
			before.wantUntouched(t, "refused", p)
			for _, e := range p.trail(t, p.a.ViewID) {
				if e.Action == provenance.ActionTestEnd || e.Action == provenance.ActionReplace {
					t.Errorf("the log says %+v", e)
				}
			}
		})
	}
}

// While somebody uploads to the other site, its folder holds pages that do not
// belong together yet. That is no version to take over: the owner is told to try
// again.
func TestATakeOverDuringAnUploadToTheOtherSite(t *testing.T) {
	for _, when := range []string{"before", "copied"} {
		t.Run(when, func(t *testing.T) {
			p, _ := takeOverPair(t)
			ag := attachAgent(t, p.env)
			before := p.before(t)
			var finish func()
			if when == "before" {
				finish = slowUpload(t, p, p.editB, p.b)
			} else {
				atStep(t, when, func() { finish = slowUpload(t, p, p.editB, p.b) })
			}
			w := p.takeOver(t, withToken("sbp_owner"), nil)
			if wantStatus(t, "take over", w, 409); w.Header().Get("Retry-After") == "" {
				t.Errorf("the answer does not say to try again: %s", w.Body)
			}
			if n := ag.calls.Load(); when == "before" && n != 0 {
				t.Errorf("%d snapshots for nothing", n)
			}
			finish()
			uploadedB := treeOf(t, p.b)
			if uploadedB["movie.mp4"] != "first half, second half" || uploadedB["index.html"] != "new" {
				t.Fatalf("the upload is not whole: %v", uploadedB)
			}
			before.treeB, before.metaB = uploadedB, p.before(t).metaB
			before.wantUntouched(t, "refused", p)

			wantStatus(t, "the next one", p.takeOver(t, withToken("sbp_owner"), nil), 200)
			before.wantTakenOver(t, p)
		})
	}
}

// Somebody writes to the other site, and nothing of it can be seen yet.
func TestATakeOverDoesNotCompareASiteThatIsBeingWrittenTo(t *testing.T) {
	p, _ := takeOverPair(t)
	before, release, released := p.before(t), make(chan struct{}), make(chan error, 1)
	atStep(t, "copied", func() {
		held := make(chan struct{})
		go func() {
			released <- p.st.WithLock(p.b.ViewID, func() error { close(held); <-release; return nil })
		}()
		<-held
	})
	w := p.takeOver(t, withToken("sbp_owner"), nil)
	close(release)
	if err := <-released; err != nil {
		t.Fatal(err)
	}
	if wantStatus(t, "take over", w, 409); w.Header().Get("Retry-After") == "" || !strings.Contains(w.Body.String(), saysUnchanged) {
		t.Errorf("the answer is %v %s", w.Header(), w.Body)
	}
	before.wantUntouched(t, "refused", p)
}

// The other site may change again as soon as it was compared. The site gets
// the files and the settings of one moment, and not the files of one and the
// settings of the next.
func TestATakeOverTakesTheOtherSiteAsItWasAtOneMoment(t *testing.T) {
	p, _ := takeOverPair(t)
	singlePage(t, p.env, p.b)
	editMeta(t, p.env, p.b, func(m *store.Meta) { m.NotFoundPage = "/about.html" })
	before := p.before(t)
	atStep(t, "checked", func() {
		saveFiles(t, p.env, p.b, map[string]string{"index.html": "newer", "lost.html": "newer"})
		editMeta(t, p.env, p.b, func(m *store.Meta) {
			m.SPAFallback, m.NotFoundPage, m.Cache = false, "/lost.html", store.CacheYear
		})
	})
	wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	p.reload(t)
	wantTree(t, "the site", uploaded(treeOf(t, p.a)), uploaded(before.treeB))
	if m := p.a.Meta; !m.SPAFallback || m.NotFoundPage != "/about.html" || m.Cache != before.metaB.Cache {
		t.Errorf("the settings are %v, %q, %q", m.SPAFallback, m.NotFoundPage, m.Cache)
	}
}

// The settings can change while the files are copied. The site gets those the
// other one had when its files were compared.
func TestATakeOverTakesTheSettingsOfTheEndOfTheCopy(t *testing.T) {
	p, _ := takeOverPair(t)
	before := p.before(t)
	atStep(t, "copied", func() {
		editMeta(t, p.env, p.b, func(m *store.Meta) {
			m.SPAFallback, m.NotFoundPage, m.Cache = true, "/about.html", store.CacheYear
		})
	})
	wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	p.reload(t)
	wantTree(t, "the site", uploaded(treeOf(t, p.a)), uploaded(before.treeB))
	if m := p.a.Meta; !m.SPAFallback || m.NotFoundPage != "/about.html" || m.Cache != store.CacheYear {
		t.Errorf("the settings are %v, %q, %q", m.SPAFallback, m.NotFoundPage, m.Cache)
	}
}

// A transfer over FTP holds nothing while it lasts. What has arrived is not
// copied, and not left out without a word: the owner is told which file it is.
// A file somebody named much like a temporary one is theirs.
func TestATakeOverNamesAFileThatIsStillArriving(t *testing.T) {
	for _, when := range []string{"before", "copied"} {
		t.Run(when, func(t *testing.T) {
			p, _ := takeOverPair(t)
			saveFiles(t, p.env, p.b, map[string]string{"notes.sbtmp": "b", "notes.sbtmp-2026": "b"})
			before := p.before(t)
			var f *store.StagedFile
			arrive := func() {
				var err error
				if f, err = p.st.OpenStaged(p.b, "docs/movie.mp4", os.O_CREATE|os.O_WRONLY, 0o644, false); err != nil {
					t.Fatal(err)
				}
				if _, err := io.WriteString(f, "first half"); err != nil {
					t.Fatal(err)
				}
			}
			if when == "before" {
				arrive()
			} else {
				atStep(t, when, arrive)
			}
			w := p.takeOver(t, withToken("sbp_owner"), nil)
			wantStatus(t, "take over", w, 409)
			if got := errorOf(t, w); !strings.Contains(got, `"docs/movie.mp4"`) || !strings.Contains(got, "stop it first") || !strings.Contains(got, saysUnchanged) || w.Header().Get("Retry-After") != "" {
				t.Errorf("the answer is %v %s", w.Header(), got)
			}
			if err := f.Close(); err != nil {
				t.Fatal(err)
			}
			before.treeB["docs/movie.mp4"], before.metaB = "first half", p.before(t).metaB
			before.wantUntouched(t, "refused", p)
			wantStatus(t, "the next one", p.takeOver(t, withToken("sbp_owner"), nil), 200)
			before.wantTakenOver(t, p)
		})
	}
}

// What is uploaded to the site while the other one is copied is in no snapshot
// and not in the owner's download. It is not thrown away.
func TestATakeOverNeverDropsAnUpload(t *testing.T) {
	late := func(t *testing.T, p *abPair) func() {
		saveFiles(t, p.env, p.a, map[string]string{"late.txt": "a"})
		return func() {}
	}
	for name, c := range map[string]struct {
		when  string
		do    func(t *testing.T, p *abPair) (finish func())
		again bool // the site is busy, and asking again is all there is to do
	}{
		"during the snapshot":                 {"during the snapshot", late, false},
		"during the copy":                     {"copied", late, false},
		"still arriving when the files go in": {"copied", func(t *testing.T, p *abPair) func() { return slowUpload(t, p, p.editA, p.a) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			ag := attachAgent(t, p.env)
			before := p.before(t)
			var finish func()
			do := func() { finish = c.do(t, p) }
			if c.when == "copied" {
				atStep(t, c.when, do)
			} else {
				ag.during = do
			}
			w := p.takeOver(t, withToken("sbp_owner"), nil)
			wantStatus(t, "take over", w, 409)
			if again := w.Header().Get("Retry-After") != ""; again != c.again || !again && !(strings.Contains(w.Body.String(), saysUnchanged) && strings.Contains(w.Body.String(), "stop it first")) {
				t.Errorf("the answer is %v %s", w.Header(), w.Body)
			}
			finish()
			if c.again {
				before.treeA["movie.mp4"], before.treeA["index.html"] = "first half, second half", "new"
			} else {
				before.treeA["late.txt"] = "a"
			}
			before.wantUntouched(t, "refused", p)
		})
	}
}

// A copied page is scanned like an uploaded one. What would hold the site is
// refused instead: the original is on the other site, and the pages this one
// shows its visitors did nothing wrong.
func TestATakeOverIsScanned(t *testing.T) {
	p, _ := takeOverPair(t)
	saveFiles(t, p.env, p.b, map[string]string{"index.html": kitHTML}) // trusted: flagged, not held
	for _, site := range []*store.Site{p.a, p.b} {                     // the plan got smaller since
		if err := p.st.SetTrusted(site, false); err != nil {
			t.Fatal(err)
		}
	}
	before := p.before(t)
	w := p.takeOver(t, withToken("sbp_owner"), nil)
	wantStatus(t, "take over", w, 403)
	if got := w.Body.String(); !strings.Contains(got, saysUnchanged) || strings.Contains(got, "telegram") {
		t.Errorf("the answer is %s", got)
	}
	before.wantUntouched(t, "refused", p)
	if w := visitAs(t, p.env, visitorA, p.a.ViewID+".sitebin.example", "/", nil); w.Code != 200 {
		t.Errorf("the site answers its visitors %d", w.Code)
	}

	// What an upload is only warned about is taken over with its warning.
	saveFiles(t, p.env, p.b, map[string]string{"index.html": `<h1>Members</h1><input type="password">`})
	wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	if p.reload(t); p.a.Meta.VisitorWarning == nil {
		t.Error("the page that asks for a password came without the warning")
	}
}

// The snapshot is of the site as it was: taken once nobody else can replace
// the files, and before the first one is copied.
func TestATakeOverTakesASnapshotFirst(t *testing.T) {
	p, _ := takeOverPair(t)
	ag := attachAgent(t, p.env)
	before := p.before(t)
	ag.during = func() {
		if _, err := p.st.BeginReplace(p.a); !errors.Is(err, store.ErrReplaceBusy) {
			t.Errorf("another replace could begin: %v", err)
		}
		staged, _ := filepath.Glob(filepath.Join(p.cfg.DataDir, "tmp", "*", "*"))
		if len(staged) > 0 {
			t.Errorf("staged before the snapshot: %v", staged)
		}
		wantTree(t, "during the snapshot", treeOf(t, p.a), before.treeA)
	}
	wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	if ag.calls.Load() != 1 {
		t.Errorf("%d snapshots", ag.calls.Load())
	}
	before.wantTakenOver(t, p)
}

// Each one snapshots the whole server and copies up to a site's cap, for a
// request of a few bytes.
func TestTakeOversAreRateLimited(t *testing.T) {
	p, _ := takeOverPair(t)
	ag := attachAgent(t, p.env)
	ag.fail.Store(true)
	var codes []int
	for range 4 {
		codes = append(codes, p.takeOver(t, withToken("sbp_owner"), nil).Code)
	}
	if !slices.Equal(codes, []int{503, 503, 503, 429}) || ag.calls.Load() != 3 {
		t.Errorf("%v with %d snapshots", codes, ag.calls.Load())
	}
}

// The files of a site are replaced by one at a time. Who comes second hears it
// before a snapshot is taken, and may ask as often as they like.
func TestATakeOverDuringAnotherReplace(t *testing.T) {
	p, _ := takeOverPair(t)
	ag := attachAgent(t, p.env)
	before := p.before(t)
	rep, err := p.st.BeginReplace(p.a)
	if err != nil {
		t.Fatal(err)
	}
	if err := rep.SaveFile("index.html", strings.NewReader("new")); err != nil {
		t.Fatal(err)
	}
	for range 4 {
		w := p.takeOver(t, withToken("sbp_owner"), nil)
		if wantStatus(t, "during another replace", w, 409); !strings.Contains(w.Body.String(), "still running") {
			t.Errorf("the answer is %s", w.Body)
		}
	}
	rep.Abort()
	before.wantUntouched(t, "refused", p)
	if ag.calls.Load() != 0 {
		t.Errorf("%d snapshots for nothing", ag.calls.Load())
	}
	wantStatus(t, "afterwards", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	before.wantTakenOver(t, p)
}

// What nobody foresaw is said without its details, which name folders of the
// server.
func TestATakeOverThatCannotReadTheFiles(t *testing.T) {
	p, _ := takeOverPair(t)
	var said *apiError
	if err := p.api.notTakenOver(p.a, &fs.PathError{Op: "read", Path: "/data/sites/x", Err: errors.New("input/output error")}); !errors.As(err, &said) ||
		said.code != 500 || strings.Contains(said.msg, "/data") || !strings.Contains(said.msg, saysUnchanged) {
		t.Errorf("%v", err)
	}
}

// Whoever closes the page has asked all the same.
func TestATakeOverOutlivesItsRequest(t *testing.T) {
	p, _ := takeOverPair(t)
	ag := attachAgent(t, p.env)
	before := p.before(t)
	ctx, leave := context.WithCancel(t.Context())
	defer leave()
	ag.during = leave
	req := bodyReq("POST", "/api/sites/"+p.editA+"/test/end", map[string]any{"use": "b"}).WithContext(ctx)
	p.public(t, withToken("sbp_owner")(req))
	before.wantTakenOver(t, p)
}

// Only what somebody uploaded to the other site is copied: no marker of
// Sitebin, and nothing a link leads to.
func TestATakeOverCopiesFilesOnly(t *testing.T) {
	p, _ := takeOverPair(t)
	secret := filepath.Join(p.cfg.DataDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(p.cfg.DataDir, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("secret"), 0o644); err != nil {
		t.Fatal(err)
	}
	dir := p.b.FilesDir()
	for name, target := range map[string]string{"out.txt": secret, "folder": outside, "in.txt": "only-b.txt", "nowhere": "missing"} {
		if err := os.Symlink(target, filepath.Join(dir, name)); err != nil {
			t.Skip("no links here:", err)
		}
	}
	for _, name := range []string{store.SPAMarker, ".sitebin-later", ".Sitebin-Later"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte("marker"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want := uploaded(treeOf(t, p.b))
	for _, name := range []string{"out.txt", "folder", "in.txt", "nowhere", ".sitebin-later", ".Sitebin-Later"} {
		if _, ok := want[name]; !ok {
			t.Fatalf("%s is not on the other site", name)
		}
		delete(want, name)
	}
	wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	p.reload(t)
	want[store.TrustedMarker] = "" // its own
	wantTree(t, "the site", treeOf(t, p.a), want)
}

// A zip from an old program brings names that are no UTF-8. They are files like
// any other.
func TestATakeOverCopiesOldNames(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such names")
	}
	p, _ := takeOverPair(t)
	saveFiles(t, p.env, p.b, map[string]string{"\xdcber uns/index.html": "b", "caf\xe9.html": "b"})
	before := p.before(t)
	wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	before.wantTakenOver(t, p)
}

// A name no upload could have is refused, by name. Half a site is no version.
func TestATakeOverRefusesANameNoSiteCanHold(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no such names")
	}
	p, _ := takeOverPair(t)
	if err := os.WriteFile(filepath.Join(p.b.FilesDir(), `back\slash.txt`), []byte("b"), 0o644); err != nil {
		t.Fatal(err)
	}
	before := p.before(t)
	w := p.takeOver(t, withToken("sbp_owner"), nil)
	wantStatus(t, "take over", w, 409)
	var got struct{ Error string }
	json.Unmarshal(w.Body.Bytes(), &got)
	if !strings.Contains(got.Error, "slash.txt") {
		t.Errorf("the answer is %s", w.Body)
	}
	before.wantUntouched(t, "refused", p)
}

// What pauses a test is no reason to keep the version that does better out:
// only the files are taken, and the site keeps its own gate.
func TestAPausedTestCanBeTakenOver(t *testing.T) {
	p, _ := takeOverPair(t)
	past := time.Now().Add(-time.Hour)
	editMeta(t, p.env, p.b, func(m *store.Meta) {
		m.ExpiresAt, m.ViewPasswordProtected, m.ViewPasswordHash = &past, true, "hash"
	})
	no := false
	editMeta(t, p.env, p.a, func(m *store.Meta) { m.QuotaABTests = &no; m.Analytics.Enabled = false })
	before := p.before(t)
	wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), map[string]any{"make_public": true}), 200)
	before.wantTakenOver(t, p)
}

// Between the files and the end of the test lies a moment in which the server
// can stop or a write can fail. Both versions are the same then, and ending
// the test again finishes it.
func TestATakeOverIsFinishedByTheNextOne(t *testing.T) {
	block := func(t *testing.T, path string) (heal func()) {
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Error(err)
		}
		return func() {
			if err := os.Remove(path); err != nil {
				t.Error(err)
			}
		}
	}
	appB := func(p *abPair) *store.Site { return p.b }
	for name, c := range map[string]struct {
		fail func(t *testing.T, p *abPair) (heal func())
		code int                         // 0 is a server that stopped
		app  func(p *abPair) *store.Site // which of the two is a single-page app
	}{
		"the server stops": {func(*testing.T, *abPair) func() { panic("the server stops") }, 0, appB},
		"the site's settings cannot be written": {func(t *testing.T, p *abPair) func() {
			return block(t, filepath.Join(p.a.Dir(), "meta.json.tmp"))
		}, 500, appB},
		"the marker of an app cannot be written": {func(t *testing.T, p *abPair) func() {
			return block(t, filepath.Join(p.a.FilesDir(), store.SPAMarker))
		}, 500, appB},
		"the marker of an app cannot be removed": {func(t *testing.T, p *abPair) func() {
			marker := filepath.Join(p.a.FilesDir(), store.SPAMarker)
			if err := os.Remove(marker); err != nil {
				t.Error(err)
			}
			block(t, marker)
			return block(t, filepath.Join(marker, "x")) // a folder that is not empty stays
		}, 500, func(p *abPair) *store.Site { return p.a }},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			attachAgent(t, p.env)
			singlePage(t, p.env, c.app(p))
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.Cache = store.CacheYear })
			before := p.before(t)
			var heal func()
			atStep(t, "committed", func() { heal = c.fail(t, p) })
			var w *httptest.ResponseRecorder
			func() {
				defer func() {
					if r := recover(); (r != nil) != (c.code == 0) {
						t.Errorf("panicked: %v", r)
					}
				}()
				w = p.takeOver(t, withToken("sbp_owner"), nil)
			}()
			if heal != nil {
				heal()
			}
			if c.code != 0 {
				wantStatus(t, "the failed one", w, c.code)
				var got struct{ Error string }
				json.Unmarshal(w.Body.Bytes(), &got)
				if !strings.Contains(got.Error, takenOver) || !strings.Contains(got.Error, "version B again") || w.Header().Get("Retry-After") != "" {
					t.Errorf("the answer is %v %s", w.Header(), w.Body)
				}
				if e := lastEntry(t, p.trail(t, p.a.ViewID)); e.Action != provenance.ActionReplace || strings.Contains(e.Detail, p.b.ViewID) || strings.Contains(e.Detail, abNameB) {
					t.Errorf("the log says %+v", e)
				}
			}

			// The files are the other version's, and the test still runs.
			p.reload(t)
			wantTree(t, "in between", uploaded(treeOf(t, p.a)), uploaded(before.treeB))
			wantMeta(t, "in between", p.a.Meta, before.metaA, "test")
			if got := p.answer(t, withToken("sbp_owner"), p.editA); got.Test.State != "running" || got.Test.Ending != "b" {
				t.Errorf("in between the test is %+v", got.Test)
			}

			// One that fails earlier than the first says nothing of the files the
			// first brought.
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.Mode = store.ModeViewer })
			w = p.takeOver(t, withToken("sbp_owner"), nil)
			if wantStatus(t, "one that is refused", w, 409); !strings.Contains(w.Body.String(), saysUnchanged) {
				t.Errorf("the answer is %s", w.Body)
			}
			editMeta(t, p.env, p.b, func(m *store.Meta) { m.Mode = store.ModeWebserver })

			w = p.takeOver(t, withToken("sbp_owner"), nil)
			wantStatus(t, "the next one", w, 200)
			before.wantTakenOver(t, p)
		})
	}
}

// The files and the end of the test go in as one step. Whoever keeps version A,
// uploads to the site or moves it in that moment comes after it: nobody hears
// that version A is kept when its files are gone.
func TestNothingComesBetweenTheFilesAndTheEnd(t *testing.T) {
	for name, do := range map[string]func(t *testing.T, p *abPair, was pairBefore){
		"version A is kept": func(t *testing.T, p *abPair, _ pairBefore) {
			w := p.testCall(t, withToken("sbp_owner"), "POST", p.editA, "/end", map[string]any{"use": "a"})
			wantStatus(t, "keeping version A", w, 409)
		},
		"a file is uploaded": func(t *testing.T, p *abPair, was pairBefore) {
			site, err := p.st.ByViewID(was.metaA.ID)
			if err == nil {
				err = p.st.SaveFile(site, "index.html", strings.NewReader("newer"))
			}
			if err != nil {
				t.Error(err)
			}
			if b, _ := os.ReadFile(filepath.Join(site.FilesDir(), "index.html")); string(b) != "newer" {
				t.Errorf("the upload is lost: %s", b)
			}
			// As it was, for the comparison.
			if err := p.st.SaveFile(site, "index.html", strings.NewReader(was.treeB["index.html"])); err != nil {
				t.Error(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			before, done := p.before(t), make(chan struct{})
			atStep(t, "committed", func() {
				go func() { defer close(done); do(t, p, before) }()
				select {
				case <-done:
					t.Error("it came in between")
				case <-time.After(100 * time.Millisecond):
				}
			})
			wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
			<-done
			before.wantTakenOver(t, p)
		})
	}
}

// The snapshot and the copy can take minutes, and until the files are swapped
// nothing of version A is gone. Whoever keeps it meanwhile is heard at once, and
// the take-over ends with nothing changed.
func TestVersionAIsKeptWhileTheCopyRuns(t *testing.T) {
	for _, during := range []string{"the snapshot", "the copy"} {
		t.Run("during "+during, func(t *testing.T) {
			p, _ := takeOverPair(t)
			before := p.before(t)
			ag := attachAgent(t, p.env)
			keep := func() {
				again := p.takeOver(t, withToken("sbp_owner"), nil)
				if wantStatus(t, "a second take-over", again, 409); !strings.Contains(again.Body.String(), "still running") {
					t.Errorf("the answer is %s", again.Body)
				}
				w := p.testCall(t, withToken("sbp_owner"), "POST", p.editA, "/end", map[string]any{"use": "a"})
				wantStatus(t, "keeping version A", w, 200)
			}
			if during == "the snapshot" {
				ag.during = keep
			} else {
				atStep(t, "copied", keep)
			}
			w := p.takeOver(t, withToken("sbp_owner"), nil)
			if wantStatus(t, "the take-over", w, 409); !strings.Contains(errorOf(t, w), "ended just now") {
				t.Errorf("the answer is %s", w.Body)
			}
			p.reload(t)
			if got := p.a.Meta.Test; got.Running() || got.Outcome != "a" {
				t.Errorf("the test is %+v", got)
			}
			before.metaA.Test, before.metaB.TestOf = p.a.Meta.Test, ""
			before.wantUntouched(t, "with version A kept", p)
		})
	}
}

// The command line locks a site from a process of its own, which waits for no
// lock of this one. A site that is locked while its files are swapped ends no
// test, and stays locked.
func TestATakeOverSeesALockOfTheCommandLine(t *testing.T) {
	p, _ := takeOverPair(t)
	before := p.before(t)
	atStep(t, "checked", func() {
		cli, err := store.New(p.cfg.DataDir, p.cfg.BaseDomain, p.cfg.MaxSiteBytes, p.cfg.MaxFiles)
		if err != nil {
			t.Error(err)
			return
		}
		site, err := cli.ByViewID(p.a.ViewID)
		if err == nil {
			_, err = cli.SetLock(site, &store.SiteLock{By: store.HoldByCLI})
		}
		if err != nil {
			t.Error(err)
		}
	})
	w := p.takeOver(t, withToken("sbp_owner"), nil)
	if wantStatus(t, "take over", w, 403); !strings.Contains(w.Body.String(), takenOver) || !strings.Contains(w.Body.String(), "locked") {
		t.Errorf("the answer is %s", w.Body)
	}
	if p.reload(t); !p.a.Meta.IsLocked() || !p.a.Meta.Test.Running() {
		t.Errorf("the lock is %v, the test %+v", p.a.Meta.Locked, p.a.Meta.Test)
	}
	wantTree(t, "the site", uploaded(treeOf(t, p.a)), uploaded(before.treeB))
	if e := lastEntry(t, p.trail(t, p.a.ViewID)); e.Action != provenance.ActionReplace || e.Files != len(uploaded(before.treeB)) {
		t.Errorf("the log says %+v about the files that are new", e)
	}
}

// Two pages that both end the test end it once, whichever is first, and the
// files are those of the version that was kept.
func TestTwoEndsOfOneTest(t *testing.T) {
	for _, other := range []string{"a", "b"} {
		t.Run("with "+other, func(t *testing.T) {
			p, _ := takeOverPair(t)
			before := p.before(t)
			codes := make(chan int, 2)
			for _, use := range []string{"b", other} {
				go func() {
					codes <- p.testCall(t, withToken("sbp_owner"), "POST", p.editA, "/end", map[string]any{"use": use}).Code
				}()
			}
			got := []int{<-codes, <-codes}
			slices.Sort(got)
			if !slices.Equal(got, []int{200, 409}) {
				t.Errorf("%v, want one that ends it and one that is told", got)
			}
			p.reload(t)
			if p.a.Meta.Test.Running() || p.b.Meta.TestOf != "" {
				t.Errorf("the test is %+v", p.a.Meta.Test)
			}
			if p.a.Meta.Test.Outcome == "b" {
				before.wantTakenOver(t, p)
				return
			}
			before.metaA.Test, before.metaB.TestOf = p.a.Meta.Test, ""
			before.wantUntouched(t, "with version A kept", p)
		})
	}
}

// Without accounts the two edit passwords are what says who manages the sites.
func TestATakeOverWithoutAccounts(t *testing.T) {
	ext.Reset()
	p := newABPair(t, nil)
	wantStatus(t, "start", p.testCall(t, withPassword(p.pwA), "POST", p.editA, "", p.startBody(map[string]any{"password": p.pwB})), 200)
	before := p.before(t)
	wantStatus(t, "one password", p.takeOver(t, withPassword(p.pwA), nil), 403)
	before.wantUntouched(t, "refused", p)
	wantStatus(t, "both", p.takeOver(t, withPassword(p.pwA), map[string]any{"password": p.pwB}), 200)
	before.wantTakenOver(t, p)
}

// leaveUnfinished ends the test with version B on a disk that fails once the
// files are in, so that the test is left ending with it.
func leaveUnfinished(t *testing.T, p *abPair, as abCaller, more map[string]any) {
	t.Helper()
	blocked := filepath.Join(p.a.Dir(), "meta.json.tmp")
	atStep(t, "committed", func() {
		if err := os.Mkdir(blocked, 0o755); err != nil {
			t.Error(err)
		}
	})
	w := p.takeOver(t, as, more)
	if wantStatus(t, "a take-over that breaks off", w, 500); !strings.Contains(w.Body.String(), takenOver) {
		t.Errorf("the answer is %s", w.Body)
	}
	if err := os.Remove(blocked); err != nil {
		t.Fatal(err)
	}
	if p.reload(t); !p.a.Meta.Test.Running() || p.a.Meta.Test.Ending != "b" {
		t.Fatalf("the test is %+v", p.a.Meta.Test)
	}
}

// hasCode reports whether one of the notices has the code.
func hasCode(list []abNotice, code string) bool {
	return slices.ContainsFunc(list, func(n abNotice) bool { return n.Code == code })
}

// A take-over that broke off is told to whoever asks for the test, also after a
// reload or on another day, and version A cannot be kept with version B's files
// on the site.
func TestAnUnfinishedTakeOverIsSaid(t *testing.T) {
	p, _ := takeOverPair(t)
	owner := withToken("sbp_owner")
	if got := p.answer(t, owner, p.editA).Test.Ending; got != "" {
		t.Errorf("a running test is ending with %q", got)
	}
	before := p.before(t)
	leaveUnfinished(t, p, owner, nil)
	if got := p.answer(t, owner, p.editA).Test; got.Ending != "b" || got.State != "running" || got.Outcome != "" {
		t.Errorf("the test is %+v", got)
	}

	keep := func() *httptest.ResponseRecorder {
		return p.testCall(t, owner, "POST", p.editA, "/end", map[string]any{"use": "a"})
	}
	w := keep()
	wantStatus(t, "keeping version A", w, 409)
	if got := errorOf(t, w); !strings.Contains(got, "version B") || !strings.Contains(got, "restore") || w.Header().Get("Retry-After") != "" {
		t.Errorf("the answer is %v %s", w.Header(), got)
	}
	if p.reload(t); !p.a.Meta.Test.Running() || p.a.Meta.Test.Ending != "b" {
		t.Errorf("a refused end left %+v", p.a.Meta.Test)
	}
	wantTree(t, "the site", uploaded(treeOf(t, p.a)), uploaded(before.treeB))

	// One file more changes nothing about it, a site with other files does.
	wantStatus(t, "an upload", p.public(t, bearer(uploadReq(t, p.editA, "more.html", "x"), "sbp_owner")), 200)
	wantStatus(t, "keeping version A after an upload", keep(), 409)
	req := uploadReq(t, p.editA, "index.html", "a new version A")
	req.URL.RawQuery = "replace=true"
	wantStatus(t, "a replace", p.public(t, bearer(req, "sbp_owner")), 200)
	if got := p.answer(t, owner, p.editA).Test; got.Ending != "" || got.State != "running" {
		t.Errorf("with files of its own the test is %+v", got)
	}
	wantStatus(t, "keeping version A after a replace", keep(), 200)
}

// What visitors get while version b's files really take the place of the site's:
// their version until the first of them goes, then version b whole from its own
// site with nobody counted, and the site's own folder once it has them all.
func TestVisitorsNeverGetAMixDuringATakeOver(t *testing.T) {
	p, _ := takeOverPair(t)
	saveFiles(t, p.env, p.a, map[string]string{"robots.txt": "a"})
	saveFiles(t, p.env, p.b, map[string]string{"robots.txt": "b"})
	since, host, id := time.Now(), viewHost(p.a), p.a.Meta.Test.ID
	other, _ := p.a.Meta.Test.Other()
	visitor := map[string]string{}
	for i := 1; len(visitor) < 2; i++ {
		ip := fmt.Sprintf("203.0.113.%d", i)
		visitor[abtest.Pick(id, clientNet(ip), other.Share)] = ip
	}
	// look asks for four pages as each of the two visitors: the start page, a
	// file that only one site has, one that only the other has, and the address's.
	look := func(when string, want map[string]string) {
		t.Helper()
		for v, ip := range visitor {
			got := ""
			for _, uri := range []string{"/", "/only-a.txt", "/only-b.txt", "/robots.txt"} {
				got += map[string]string{p.a.ViewID: "a", p.b.ViewID: "b"}[folderOf(t, p.env, ip, host, uri)]
			}
			if got != want[v] {
				t.Errorf("%s, a visitor of version %s gets the folders %s, want %s", when, v, got, want[v])
			}
			req := navReq(host, "/")
			req.Header.Set("X-Forwarded-For", ip)
			p.internal(t, req)
		}
	}
	each, whole := map[string]string{"a": "aaba", "b": "baba"}, map[string]string{"a": "bbba", "b": "bbba"}
	steps := []string{}
	setting(t, &takeOverStep, func(at string) {
		steps = append(steps, at)
		look(at, map[string]map[string]string{"copied": each, "checked": each, "committed": whole}[at])
	})
	wantStatus(t, "take over", p.takeOver(t, withToken("sbp_owner"), nil), 200)
	if want := []string{"copied", "checked", "committed"}; !slices.Equal(steps, want) {
		t.Errorf("the steps were %q, want %q", steps, want)
	}
	look("afterwards", map[string]string{"a": "aaaa", "b": "aaaa"})
	count := map[string]int{}
	for _, r := range analyticsRecords(t, p.env, p.a, since) {
		count[r.Vr]++
	}
	if want := map[string]int{id + ":a": 2, id + ":b": 2, "": 4}; !maps.Equal(count, want) {
		t.Errorf("counted %v, want %v", count, want)
	}
}

// A test can be ending before the first file has moved: the server stopped just
// then, or a follower became the writer after it had heard of the end and before
// it had a file. So nothing that is said of it claims that version B's files are
// there. It is finished as any other.
func TestATestCanBeEndingBeforeAFileHasMoved(t *testing.T) {
	p, _ := takeOverPair(t)
	before, owner := p.before(t), withToken("sbp_owner")
	endingWith(t, p.env, p.a)
	w := p.testCall(t, owner, "POST", p.editA, "/end", map[string]any{"use": "a"})
	wantStatus(t, "keeping version A", w, 409)
	said := map[string]string{"the refusal": errorOf(t, w)}
	for _, state := range []string{partRunning, partPaused} {
		said["an agent, "+state] = abWarnings["a"][partEnding+state]
	}
	for who, text := range said {
		if !strings.Contains(text, "version B's files may") || strings.Contains(text, "have replaced") || strings.Contains(text, "are replacing") {
			t.Errorf("%s says %q", who, text)
		}
	}
	wantStatus(t, "finishing it", p.takeOver(t, owner, nil), 200)
	before.wantTakenOver(t, p)
}

// A backup restored over one of the two sites replaces the files of that site
// and nothing else: the test goes on with them. Over the site itself it also
// ends what an unfinished take-over left, over version B it is what the next
// take-over brings.
func TestABackupIsRestoredDuringATest(t *testing.T) {
	owner, version := withToken("sbp_owner"), map[string]string{"index.html": "<title>before</title>", "before.txt": "x"}
	for _, unfinished := range []bool{false, true} {
		for _, over := range []string{"a", "b"} {
			t.Run(fmt.Sprintf("over %s, unfinished %v", over, unfinished), func(t *testing.T) {
				p, _ := takeOverPair(t)
				if unfinished {
					leaveUnfinished(t, p, owner, nil)
				}
				before := p.before(t)
				edit, site, other, otherTree := p.editA, p.a, p.b, before.treeB
				if over == "b" {
					edit, site, other, otherTree = p.editB, p.b, p.a, before.treeA
				}
				attachBackups(t, p.env, site.ViewID, version)
				req := httptest.NewRequest("POST", "/api/sites/"+edit+"/backups/nightly-kit/restore", nil)
				wantStatus(t, "the restore", p.public(t, owner(req)), 200)
				wantTree(t, "the restored site", uploaded(treeOf(t, site)), version)
				wantTree(t, "the other site", treeOf(t, other), otherTree)

				want := ""
				if unfinished && over == "b" {
					want = "b"
				}
				if got := p.answer(t, owner, p.editA).Test; got.State != "running" || got.Ending != want {
					t.Errorf("the test is %+v, want it running and ending with %q", got, want)
				}
				keep := func() int {
					return p.testCall(t, owner, "POST", p.editA, "/end", map[string]any{"use": "a"}).Code
				}
				if over == "a" {
					if code := keep(); code != 200 {
						t.Errorf("keeping version A: %d", code)
					}
					return
				}
				if unfinished {
					if code := keep(); code != 409 {
						t.Errorf("keeping version A with version B's files on the site: %d", code)
					}
				}
				wantStatus(t, "taking over version B", p.takeOver(t, owner, nil), 200)
				wantTree(t, "the site", uploaded(treeOf(t, p.a)), version)
			})
		}
	}
}

// Version B can be gone when its take-over is to be finished. Then nothing can
// be copied any more, and the test ends with what is on the site.
func TestAnUnfinishedTakeOverOfASiteThatIsGone(t *testing.T) {
	owner := withToken("sbp_owner")
	for name, c := range map[string]struct {
		as   string
		do   func(t *testing.T, p *abPair)
		code int
		says string
	}{
		"deleted": {"sbp_owner", func(t *testing.T, p *abPair) {
			if err := p.st.Delete(p.b); err != nil {
				t.Fatal(err)
			}
		}, 200, ""},
		"deleted, not whole": {"sbp_owner", func(t *testing.T, p *abPair) { unfinished(t, p.env, p.b.ViewID) }, 200, ""},
		"given away": {"sbp_owner", func(t *testing.T, p *abPair) {
			if _, err := p.st.TransferOwner(p.b, "acct-1", "acct-3", nil, nil); err != nil {
				t.Fatal(err)
			}
		}, 200, ""},
		"not shared any more": {"sbp_admin", func(t *testing.T, p *abPair) {
			shareWith(t, p.env, p.a.ViewID, store.SiteAdmin{Account: "acct-2"})
		}, 200, ""},
		// What can be repaired is no reason to end with half of the files.
		"locked": {"sbp_owner", func(t *testing.T, p *abPair) {
			if _, err := p.st.SetLock(p.b, &store.SiteLock{By: store.LockByAdmin}); err != nil {
				t.Fatal(err)
			}
		}, 409, "is locked"},
		"closed to visitors":   {"sbp_owner", func(t *testing.T, p *abPair) { closeSite(t, p.env, p.b.ViewID) }, 409, "is closed to visitors"},
		"without a start page": {"sbp_owner", func(t *testing.T, p *abPair) { removeFiles(t, p.b, "index.html") }, 409, "no start page"},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			leaveUnfinished(t, p, owner, nil)
			editMeta(t, p.env, p.a, func(m *store.Meta) { m.SPAFallback = true }) // not version B's
			c.do(t, p)
			was, err := p.st.ByViewID(p.a.ViewID)
			if err != nil {
				t.Fatal(err)
			}
			tree := treeOf(t, p.a)
			w := p.takeOver(t, withToken(c.as), nil)
			wantStatus(t, "the end", w, c.code)
			now, err := p.st.ByViewID(p.a.ViewID)
			if err != nil {
				t.Fatal(err)
			}
			wantTree(t, "the site", treeOf(t, p.a), tree)
			if c.code != 200 {
				if got := errorOf(t, w); !strings.Contains(got, c.says) || !strings.Contains(got, saysUnchanged) || !strings.Contains(got, "restore") || strings.Contains(got, "goes on") {
					t.Errorf("the answer is %s", got)
				}
				wantMeta(t, "the site", now.Meta, was.Meta)
				return
			}
			var got abAnswer
			decodeInto(t, w, &got)
			if got.Test.State != "ended" || got.Test.Outcome != "b" || !hasCode(got.Warnings, "unfinished") {
				t.Errorf("the answer is %s", w.Body)
			}
			// The warning comes once. That it was not all is said for good.
			for when, test := range map[string]string{"at the end": got.Test.Ending, "after a reload": p.answer(t, owner, p.editA).Test.Ending} {
				if test != "b" {
					t.Errorf("%s nothing says that the files may not be all: %q", when, test)
				}
			}
			for _, s := range []string{abNameB, p.editB, p.b.ViewID} {
				if strings.Contains(w.Body.String(), s) {
					t.Errorf("the answer names the other site: %s", w.Body)
				}
			}
			wantMeta(t, "the site", now.Meta, was.Meta, "test")
			if e := lastEntry(t, p.trail(t, p.a.ViewID)); e.Action != provenance.ActionTestEnd || e.Detail != provenance.DetailEndedAsItIs {
				t.Errorf("the log says %+v", e)
			}
		})
	}
}

// The snapshot before a take-over is of files that are gone already when it only
// finishes another one. So it is no reason to leave the site in halves for as
// long as the snapshots agent is down. What was done to the site since then can
// be lost, and the answer says so.
func TestAnUnfinishedTakeOverNeedsNoSnapshot(t *testing.T) {
	p, _ := takeOverPair(t)
	ag := attachAgent(t, p.env)
	before := p.before(t)
	leaveUnfinished(t, p, withToken("sbp_owner"), nil)
	ag.fail.Store(true)
	w := p.takeOver(t, withToken("sbp_owner"), nil)
	wantStatus(t, "finishing it", w, 200)
	if ag.calls.Load() != 2 {
		t.Errorf("%d snapshots were asked for, want one each time", ag.calls.Load())
	}
	var got abAnswer
	if decodeInto(t, w, &got); len(got.Warnings) != 1 || got.Warnings[0].Code != "no_snapshot" {
		t.Errorf("the answer is %s", w.Body)
	}
	before.wantTakenOver(t, p)
}

// With a snapshot, or on a server that keeps none, there is nothing to say.
func TestAFinishedTakeOverSaysNothingOfSnapshots(t *testing.T) {
	for name, agent := range map[string]bool{"with an agent": true, "without": false} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			if agent {
				attachAgent(t, p.env)
			}
			leaveUnfinished(t, p, withToken("sbp_owner"), nil)
			w := p.takeOver(t, withToken("sbp_owner"), nil)
			wantStatus(t, "finishing it", w, 200)
			var got abAnswer
			if decodeInto(t, w, &got); len(got.Warnings) != 0 {
				t.Errorf("the answer is %s", w.Body)
			}
		})
	}
}

// A view password stays with its site, so the files of a version B that has one
// become public on a site that has none. Whoever takes them over has to say that
// they know, and the answer says it again. It counts what is true when the files
// are swapped: a password that came or went before that is seen.
func TestTheFilesOfAProtectedVersionBBecomePublic(t *testing.T) {
	protect := func(on bool) func(*store.Meta) {
		return func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = on, "hash" }
	}
	for name, c := range map[string]struct {
		a, b      bool // which site has a password at first
		lateA     *bool
		lateB     *bool
		known     bool // the request says make_public
		refused   bool
		snapshots int32 // asked for by a refused request
		said      bool
	}{
		"neither has one":                       {},
		"neither has one, but known":            {known: true},
		"version b has one":                     {b: true, refused: true},
		"version b has one, and known":          {b: true, known: true, said: true},
		"both have one":                         {a: true, b: true},
		"the site alone has one":                {a: true},
		"version b gets one during the copy":    {lateB: new(true), refused: true, snapshots: 1},
		"it gets one during the copy, known":    {lateB: new(true), known: true, said: true},
		"both have one, then the site has none": {a: true, b: true, lateA: new(false), refused: true, snapshots: 1},
		"version b's goes during the copy":      {b: true, lateB: new(false), known: true},
		"the site gets one during the copy":     {b: true, lateA: new(true), known: true},
	} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			ag := attachAgent(t, p.env)
			editMeta(t, p.env, p.a, protect(c.a))
			editMeta(t, p.env, p.b, protect(c.b))
			if got := p.answer(t, withToken("sbp_owner"), p.editA).Test.Versions; got[1].Password != c.b || got[0].Password {
				t.Errorf("the versions are %+v", got)
			}
			atStep(t, "copied", func() {
				if c.lateA != nil {
					editMeta(t, p.env, p.a, protect(*c.lateA))
				}
				if c.lateB != nil {
					editMeta(t, p.env, p.b, protect(*c.lateB))
				}
			})
			known, body := map[string]any{"make_public": true}, map[string]any{}
			if c.known {
				body = known
			}
			tree := treeOf(t, p.a)
			w := p.takeOver(t, withToken("sbp_owner"), body)
			if c.refused {
				wantStatus(t, "take over", w, 409)
				var got struct {
					Error    string     `json:"error"`
					Refusals []abNotice `json:"refusals"`
				}
				json.Unmarshal(w.Body.Bytes(), &got)
				if len(got.Refusals) != 1 || got.Refusals[0].Code != "make_public" || got.Refusals[0].Text != got.Error ||
					!strings.Contains(got.Error, "public") || !strings.Contains(got.Error, saysUnchanged) || w.Header().Get("Retry-After") != "" {
					t.Errorf("the answer is %v %s", w.Header(), w.Body)
				}
				wantTree(t, "the site", treeOf(t, p.a), tree)
				noStaging(t, p)
				if ag.calls.Load() != c.snapshots {
					t.Errorf("%d snapshots were taken, want %d", ag.calls.Load(), c.snapshots)
				}
				c.said, w = true, p.takeOver(t, withToken("sbp_owner"), known)
			}
			wantStatus(t, "take over", w, 200)
			var got abAnswer
			if decodeInto(t, w, &got); hasCode(got.Warnings, "password") != c.said || got.Test.Outcome != "b" {
				t.Errorf("the answer is %s", w.Body)
			}
		})
	}
}

// Finishing a take-over puts the rest of the same files on the site, so it is
// asked about in the same way. And who may not take over learns that first.
func TestAnUnfinishedTakeOverAsksAboutThePublicToo(t *testing.T) {
	p, _ := takeOverPair(t)
	before, owner := p.before(t), withToken("sbp_owner")
	leaveUnfinished(t, p, owner, nil)
	editMeta(t, p.env, p.b, func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = true, "hash" })
	p.reload(t)
	before.metaB = p.b.Meta
	w := p.takeOver(t, withPassword(p.pwA), nil)
	if wantStatus(t, "without version b's password", w, 403); strings.Contains(w.Body.String(), "public") {
		t.Errorf("the answer is %s", w.Body)
	}
	w = p.takeOver(t, owner, nil)
	if wantStatus(t, "finishing it", w, 409); !strings.Contains(w.Body.String(), `"make_public"`) || !strings.Contains(w.Body.String(), "still unfinished") ||
		!strings.Contains(w.Body.String(), "is public here already") {
		t.Errorf("the answer is %s", w.Body)
	}
	wantStatus(t, "finishing it, and known", p.takeOver(t, owner, map[string]any{"make_public": true}), 200)
	before.wantTakenOver(t, p)
}

// Known or not, a take-over that broke off serves nobody from a site that is
// behind a password. The test is paused by it, so everybody gets what is on the
// tested site by then, and nobody is counted, until the take-over is finished.
func TestAnUnfinishedTakeOverNeverServesAProtectedVersion(t *testing.T) {
	p, _ := takeOverPair(t)
	before, owner := p.before(t), withToken("sbp_owner")
	editMeta(t, p.env, p.b, func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = true, "hash" })
	before.metaB = p.b.Meta
	known := map[string]any{"make_public": true}
	leaveUnfinished(t, p, owner, known)
	for _, ip := range []string{visitorA, visitorB} {
		for _, uri := range []string{"/", "/only-b.txt", "/only-a.txt"} {
			if got := folderOf(t, p.env, ip, viewHost(p.a), uri); got != p.a.ViewID {
				t.Errorf("%s gets %s from the site %s", ip, uri, got)
			}
		}
	}
	var got abAnswer
	decodeInto(t, p.testCall(t, owner, "GET", p.editA, "", nil), &got)
	if got.Test.State != "paused" || got.Test.PausedBy != "password" || got.Test.Ending != "b" {
		t.Errorf("the test is %+v", got.Test)
	}
	wantStatus(t, "finishing it", p.takeOver(t, owner, known), 200)
	before.wantTakenOver(t, p)
}

// Who ends a test through the API sees no page that says what visitors get after
// a take-over that broke off between the site's old files and version b's, so
// the answer says it, and so does the test's own while it is paused.
func TestABrokenOffTakeOverSaysWhatVisitorsGet(t *testing.T) {
	const (
		fromB = "every visitor gets version B, straight from its own site"
		mixed = "a mix of both versions"
	)
	for name, protected := range map[string]bool{"version b is served": false, "version b has a view password": true} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			owner, known := withToken("sbp_owner"), map[string]any{"make_public": true}
			if protected {
				editMeta(t, p.env, p.b, func(m *store.Meta) { m.ViewPasswordProtected, m.ViewPasswordHash = true, "hash" })
			}
			before := p.before(t)
			// A replace keeps a marker, so this folder is in the way of the staged one.
			marker := filepath.Join(p.a.FilesDir(), store.SPAMarker)
			atStep(t, "checked", func() {
				staged, _ := filepath.Glob(filepath.Join(p.cfg.DataDir, "tmp", "replace-*"))
				if len(staged) != 1 {
					t.Fatalf("the staged files are in %v", staged)
				}
				if err := errors.Join(os.WriteFile(filepath.Join(staged[0], store.SPAMarker), nil, 0o644),
					os.MkdirAll(filepath.Join(marker, "x"), 0o755)); err != nil {
					t.Fatal(err)
				}
			})
			w := p.takeOver(t, owner, known)
			wantStatus(t, "a take-over that breaks off", w, 500)
			says, not, folder := fromB, mixed, p.b.ViewID
			if protected {
				says, not, folder = mixed, fromB, p.a.ViewID
			}
			if got := errorOf(t, w); !strings.Contains(got, "incomplete") || strings.Contains(got, takenOver) || !strings.Contains(got, says) || strings.Contains(got, not) || !strings.HasSuffix(got, takeOverAgain) {
				t.Errorf("the answer is %s", got)
			}
			if _, there := treeOf(t, p.a)["index.html"]; there {
				t.Error("the site still has a start page, so nothing broke off")
			}
			for _, ip := range []string{visitorA, visitorB} {
				if got := folderOf(t, p.env, ip, viewHost(p.a), "/"); got != folder {
					t.Errorf("%s gets the start page from the site %s", ip, got)
				}
			}
			if got := p.answer(t, owner, p.editA).Test; got.Ending != "b" || (got.State == "paused") != protected || strings.Contains(got.PausedText, mixed) != protected {
				t.Errorf("the test is %+v", got)
			}

			if err := os.RemoveAll(marker); err != nil {
				t.Fatal(err)
			}
			wantStatus(t, "finishing it", p.takeOver(t, owner, known), 200)
			before.wantTakenOver(t, p)
		})
	}
}

// With a snapshots agent the owner is told where the site's earlier files are.
func TestAnUnfinishedEndNamesTheBackupsWhereThereAreAny(t *testing.T) {
	for name, agent := range map[string]bool{"without": false, "with": true} {
		t.Run(name, func(t *testing.T) {
			p, _ := takeOverPair(t)
			if agent {
				attachAgent(t, p.env)
			}
			leaveUnfinished(t, p, withToken("sbp_owner"), nil)
			if err := p.st.Delete(p.b); err != nil {
				t.Fatal(err)
			}
			w := p.takeOver(t, withToken("sbp_owner"), nil)
			if wantStatus(t, "the end", w, 200); strings.Contains(w.Body.String(), "Backups") != agent {
				t.Errorf("the answer is %s", w.Body)
			}
		})
	}
}

// Without accounts only the password can say whose version B is: who does not
// give it is asked for it.
func TestAnUnfinishedTakeOverAsksForThePassword(t *testing.T) {
	ext.Reset()
	p := newABPair(t, nil)
	as, both := withPassword(p.pwA), map[string]any{"password": p.pwB}
	wantStatus(t, "start", p.testCall(t, as, "POST", p.editA, "", p.startBody(both)), 200)
	before := p.before(t)
	leaveUnfinished(t, p, as, both)
	wantStatus(t, "without the password", p.takeOver(t, as, nil), 403)
	wantStatus(t, "with a wrong one", p.takeOver(t, as, map[string]any{"password": "x"}), 403)
	wantStatus(t, "with it", p.takeOver(t, as, both), 200)
	before.wantTakenOver(t, p)
}

// Between the gate and the end the site can get files of its own, and version B
// is gone: then there is nothing to finish.
func TestAnUnfinishedEndAsksAgainUnderTheLock(t *testing.T) {
	p, _ := takeOverPair(t)
	leaveUnfinished(t, p, withToken("sbp_owner"), nil)
	w := lateCall(p, withToken("sbp_owner"), "/end", map[string]any{"use": "b"}, func() {
		if err := p.st.Delete(p.b); err != nil {
			t.Error(err)
		}
		req := uploadReq(t, p.editA, "index.html", "a new version A")
		req.URL.RawQuery = "replace=true"
		wantStatus(t, "a replace", p.public(t, bearer(req, "sbp_owner")), 200)
	})
	wantStatus(t, "the end", w, 409)
	site, err := p.st.ByViewID(p.a.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if !site.Meta.Test.Running() || !strings.Contains(w.Body.String(), "files of its own") {
		t.Errorf("the test is %+v, the answer %s", site.Meta.Test, w.Body)
	}
}
