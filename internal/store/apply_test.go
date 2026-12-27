package store

import (
	"bytes"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/storetest"
)

// Fixed ids, so that two fixtures build equal trees.
const (
	applySite    = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	applyEdit    = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
	applyOther   = "cccccccccccccccccccccccccc"
	applyStaging = "cluster/node/staging"
)

var (
	applyT0      = time.Date(2026, 11, 10, 12, 0, 0, 0, time.UTC)
	siteBase     = sitesDirName + "/" + applySite
	siteFiles    = siteBase + "/files"
	siteMetaRel  = siteBase + "/meta.json"
	siteTrustRel = siteFiles + "/" + TrustedMarker
	otherFiles   = sitesDirName + "/" + applyOther + "/files"
	errCrash     = errors.New("simulated crash")
	applySteps   = []string{"plan", "strict", "files", "deletions", "final"}
)

// applyOptions are a follower's: the node-local entries denied (a copy of
// ee/cluster/units.NodeLocal(), which internal/ cannot import), staging
// below cluster/node.
func applyOptions() ApplierOptions {
	return ApplierOptions{StagingRel: applyStaging, Deny: []string{
		"cluster/cluster.json", "cluster/node", "cluster/lock", "cluster/left", "cluster/inbox",
		"caddy/Caddyfile", "caddy/locks", "caddy-home", "gitstate", "tmp", "db-dumps", "db-restore",
	}}
}

// applyFixture is a follower's data folder, built by hand so that two
// fixtures are equal trees.
type applyFixture struct {
	t   *testing.T
	dir string
	a   *Applier
}

func newApplyFixture(t *testing.T, o ApplierOptions) *applyFixture {
	t.Helper()
	f := &applyFixture{t: t, dir: t.TempDir()}
	// Read-only folders would keep a non-root TempDir from being removed;
	// this runs before that removal.
	t.Cleanup(func() {
		filepath.WalkDir(f.dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.IsDir() {
				os.Chmod(p, 0o755)
			}
			return nil
		})
	})
	// A follower always has its node folder: its identity lives there.
	if err := os.MkdirAll(f.abs("cluster/node"), 0o700); err != nil {
		t.Fatal(err)
	}
	f.a = f.open(o)
	return f
}

// open opens another applier over the fixture's folder: a restarted process.
func (f *applyFixture) open(o ApplierOptions) *Applier {
	f.t.Helper()
	a, err := OpenApplier(f.dir, o)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { a.Close() })
	return a
}

func (f *applyFixture) abs(rel string) string { return filepath.Join(f.dir, filepath.FromSlash(rel)) }

// write puts a local file in place with its time and mode.
func (f *applyFixture) write(rel, content string, mtime time.Time, mode os.FileMode) {
	f.t.Helper()
	p := f.abs(rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		f.t.Fatal(err)
	}
	if err := os.Chtimes(p, mtime, mtime); err != nil {
		f.t.Fatal(err)
	}
}

func (f *applyFixture) exists(rel string) bool {
	_, err := os.Lstat(f.abs(rel))
	return err == nil
}

func (f *applyFixture) read(rel string) string {
	f.t.Helper()
	b, err := os.ReadFile(f.abs(rel))
	if err != nil {
		f.t.Fatal(err)
	}
	return string(b)
}

// local is the entry of an existing local file, as a manifest lists it.
func (f *applyFixture) local(rel string) Entry {
	f.t.Helper()
	fi, err := os.Lstat(f.abs(rel))
	if err != nil {
		f.t.Fatal(err)
	}
	return Entry{Path: rel, Type: EntryFile, Size: fi.Size(), Mtime: fi.ModTime().UnixNano(), Mode: uint32(fi.Mode().Perm())}
}

func testMeta(mut func(*Meta)) Meta {
	m := Meta{ID: applySite, EditID: applyEdit, Mode: ModeWebserver, CustomDomains: []string{}, Forms: []Form{},
		CreatedAt: applyT0, UpdatedAt: applyT0}
	if mut != nil {
		mut(&m)
	}
	return m
}

func protectedMeta(mut func(*Meta)) Meta {
	return testMeta(func(m *Meta) {
		m.ViewPasswordProtected, m.ViewPasswordHash = true, "hash-1"
		if mut != nil {
			mut(m)
		}
	})
}

func metaWrite(t *testing.T, m Meta, mtime time.Time) *MetaWrite {
	t.Helper()
	b, err := EncodeMeta(m)
	if err != nil {
		t.Fatal(err)
	}
	return &MetaWrite{Bytes: b, Mtime: mtime.UnixNano(), Mode: 0o644}
}

func (f *applyFixture) writeMeta(m Meta) {
	f.t.Helper()
	b, err := EncodeMeta(m)
	if err != nil {
		f.t.Fatal(err)
	}
	f.write(sitesDirName+"/"+m.ID+"/meta.json", string(b), applyT0, 0o644)
}

// meta reads the site's meta.json; ok is false when there is none.
func (f *applyFixture) meta() (Meta, bool) {
	f.t.Helper()
	b, err := os.ReadFile(f.abs(siteMetaRel))
	if errors.Is(err, fs.ErrNotExist) {
		return Meta{}, false
	}
	if err != nil {
		f.t.Fatal(err)
	}
	m, err := DecodeMeta(b)
	if err != nil {
		f.t.Fatal(err)
	}
	return m, true
}

func (f *applyFixture) stage(unit string) *Staged {
	f.t.Helper()
	roots, ok := CoreUnitRoots(unit)
	if !ok {
		f.t.Fatalf("no core unit %s", unit)
	}
	st, err := f.a.Stage(unit, roots)
	if err != nil {
		f.t.Fatal(err)
	}
	return st
}

// stageFile writes a staged copy for rel and returns its entry.
func stageFile(t *testing.T, st *Staged, rel, content string, mtime time.Time, mode uint32) Entry {
	t.Helper()
	w, err := st.File(rel)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, content); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return Entry{Path: rel, Type: EntryFile, Size: int64(len(content)), Mtime: mtime.UnixNano(), Mode: mode}
}

func dirEntry(rel string) Entry { return Entry{Path: rel, Type: EntryDir, Mode: 0o755} }

// take records the tree without the applier's staging.
func (f *applyFixture) take() storetest.Snapshot {
	f.t.Helper()
	return storetest.Take(f.t, f.dir, storetest.Options{Skip: func(rel string, _ bool) bool {
		return rel == applyStaging || strings.HasPrefix(rel, applyStaging+"/")
	}})
}

// stagingLeft lists what is left in the staging folder.
func (f *applyFixture) stagingLeft() []string {
	f.t.Helper()
	ents, err := os.ReadDir(f.abs(applyStaging))
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var names []string
	for _, e := range ents {
		names = append(names, e.Name())
	}
	return names
}

// stepView is the tree, the meta and the trust marker after one step.
type stepView struct {
	snap    storetest.Snapshot
	meta    Meta
	hasMeta bool
	trusted bool
}

func (v stepView) has(rel string) bool { _, ok := v.snap[rel]; return ok }

// record returns a between hook that records a view after every step.
func (f *applyFixture) record() (map[string]stepView, func(string) error) {
	views := map[string]stepView{}
	return views, func(step string) error {
		m, ok := f.meta()
		views[step] = stepView{snap: f.take(), meta: m, hasMeta: ok, trusted: f.exists(siteTrustRel)}
		return nil
	}
}

func allSteps(t *testing.T, views map[string]stepView) {
	t.Helper()
	for _, s := range applySteps {
		if _, ok := views[s]; !ok {
			t.Fatalf("between never ran for %q (ran: %v)", s, views)
		}
	}
}

func canSymlink(t *testing.T) bool {
	dir := t.TempDir()
	return os.Symlink("x", filepath.Join(dir, "l")) == nil
}

func sitePlan(entries []Entry, del []string) Plan {
	return Plan{Unit: SiteUnit(applySite), Site: applySite, Entries: entries, Delete: del}
}

func TestCommitOrderPasswordOn(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
	prot := metaWrite(t, protectedMeta(nil), applyT0.Add(time.Minute))

	st := f.stage(SiteUnit(applySite))
	priv := stageFile(t, st, siteFiles+"/private.html", "private", applyT0.Add(time.Minute), 0o644)
	p := sitePlan([]Entry{dirEntry(siteFiles), f.local(siteFiles + "/index.html"), priv}, []string{})
	p.Strict, p.Final = prot, prot
	views, between := f.record()
	if err := st.Commit(p, between); err != nil {
		t.Fatal(err)
	}
	allSteps(t, views)
	if v := views["strict"]; !v.meta.ViewPasswordProtected || v.has(priv.Path) {
		t.Errorf("after strict: protected=%v, private file present=%v", v.meta.ViewPasswordProtected, v.has(priv.Path))
	}
	if v := views["files"]; !v.meta.ViewPasswordProtected || !v.has(priv.Path) {
		t.Errorf("after files: protected=%v, private file present=%v", v.meta.ViewPasswordProtected, v.has(priv.Path))
	}
	for _, s := range applySteps {
		if v := views[s]; v.has(priv.Path) && !v.meta.ViewPasswordProtected {
			t.Errorf("after %s the private file is there without the password", s)
		}
	}
	if got := f.read(priv.Path); got != "private" {
		t.Errorf("private file = %q", got)
	}
	if left := f.stagingLeft(); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}
}

func TestCommitOrderPasswordOff(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(protectedMeta(nil))
	f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
	f.write(siteFiles+"/private.html", "private", applyT0, 0o644)

	st := f.stage(SiteUnit(applySite))
	p := sitePlan([]Entry{dirEntry(siteFiles), f.local(siteFiles + "/index.html")}, []string{siteFiles + "/private.html"})
	p.Strict = metaWrite(t, protectedMeta(nil), applyT0) // keeps the password
	p.Final = metaWrite(t, testMeta(nil), applyT0.Add(time.Minute))
	views, between := f.record()
	if err := st.Commit(p, between); err != nil {
		t.Fatal(err)
	}
	allSteps(t, views)
	priv := siteFiles + "/private.html"
	if v := views["files"]; !v.meta.ViewPasswordProtected {
		t.Error("after files the meta is unprotected")
	}
	if v := views["deletions"]; v.has(priv) || !v.meta.ViewPasswordProtected {
		t.Errorf("after deletions: private file present=%v, protected=%v", v.has(priv), v.meta.ViewPasswordProtected)
	}
	if v := views["final"]; v.meta.ViewPasswordProtected {
		t.Error("after final the meta is still protected")
	}
	for _, s := range applySteps {
		if v := views[s]; v.has(priv) && !v.meta.ViewPasswordProtected {
			t.Errorf("after %s the private file is there without the password", s)
		}
	}
}

// A field of the test that this version does not know is no reason to refuse a
// site: it is kept as the writer wrote it, and what is known counts.
func TestAFollowerKeepsAFieldItDoesNotKnow(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	test := aTest(testSiteB)
	test.Ending = "b"
	final := metaWrite(t, testMeta(func(m *Meta) { m.Test = &test }), applyT0.Add(time.Minute))
	final.Bytes = bytes.Replace(final.Bytes, []byte(`"ending": "b"`), []byte(`"of_a_later_version": {"x": 1}`), 1)
	if !bytes.Contains(final.Bytes, []byte("later_version")) {
		t.Fatalf("the test says nothing of its end:\n%s", final.Bytes)
	}
	p := sitePlan(nil, nil)
	p.Final = final
	if err := f.stage(SiteUnit(applySite)).Commit(p, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.read(siteMetaRel); got != string(final.Bytes) {
		t.Errorf("meta.json is\n%s", got)
	}
	if m, _ := f.meta(); !m.Test.Running() || m.Test.ID != test.ID {
		t.Errorf("the test is %+v", m.Test)
	}
}

func TestCommitOrderTrust(t *testing.T) {
	page := siteFiles + "/new.html"
	t.Run("untrust", func(t *testing.T) {
		f := newApplyFixture(t, applyOptions())
		f.writeMeta(testMeta(nil))
		f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
		f.write(siteTrustRel, "", applyT0, 0o644)

		st := f.stage(SiteUnit(applySite))
		p := sitePlan([]Entry{dirEntry(siteFiles), f.local(siteFiles + "/index.html"),
			stageFile(t, st, page, "<script>x</script>", applyT0, 0o644)}, nil)
		p.Untrust = true
		p.Final = metaWrite(t, testMeta(nil), applyT0)
		views, between := f.record()
		if err := st.Commit(p, between); err != nil {
			t.Fatal(err)
		}
		allSteps(t, views)
		if v := views["strict"]; v.trusted || v.has(page) {
			t.Errorf("after strict: trusted=%v, new page present=%v", v.trusted, v.has(page))
		}
		if v := views["files"]; v.trusted || !v.has(page) {
			t.Errorf("after files: trusted=%v, new page present=%v", v.trusted, v.has(page))
		}
		for _, s := range applySteps {
			if v := views[s]; v.has(page) && v.trusted {
				t.Errorf("after %s the new page is there with the trust marker", s)
			}
		}
		if f.exists(siteTrustRel) {
			t.Error("the marker is back")
		}
	})
	t.Run("trust", func(t *testing.T) {
		f := newApplyFixture(t, applyOptions())
		f.writeMeta(testMeta(nil))
		st := f.stage(SiteUnit(applySite))
		p := sitePlan([]Entry{dirEntry(siteFiles), stageFile(t, st, page, "<script>x</script>", applyT0, 0o644)}, nil)
		p.Final = metaWrite(t, testMeta(nil), applyT0)
		markT := applyT0.Add(time.Hour)
		p.Trust = &Entry{Path: siteTrustRel, Type: EntryFile, Mtime: markT.UnixNano(), Mode: 0o644}
		views, between := f.record()
		if err := st.Commit(p, between); err != nil {
			t.Fatal(err)
		}
		allSteps(t, views)
		for _, s := range applySteps[:4] {
			if views[s].trusted {
				t.Errorf("the marker is there after %s", s)
			}
		}
		if !views["final"].trusted {
			t.Fatal("no marker after final")
		}
		fi, err := os.Stat(f.abs(siteTrustRel))
		if err != nil || fi.Size() != 0 || !fi.ModTime().Equal(markT) {
			t.Errorf("marker = %v, %v", fi, err)
		}
	})
}

func TestCommitSiteGone(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
	f.write(siteFiles+"/sub/a.txt", "a", applyT0, 0o644)
	// What this node wrote of the site's databases while it was the writer.
	const other = "someothersite"
	for _, id := range []string{applySite, other} {
		f.write("db-restore/"+id+"/db.mysql.sql", "waits", applyT0, 0o600)
		f.write("db-restore/"+id+"/db.new/app/t.ibd", "half built", applyT0, 0o600)
		f.write("db-dumps/"+id+"/db.mysql.sql", "a backup's", applyT0, 0o600)
	}
	if err := f.stage(SiteUnit(applySite)).Commit(Plan{Unit: SiteUnit(applySite), Site: applySite, Final: metaWrite(t, testMeta(nil), applyT0)}, nil); err != nil {
		t.Fatal(err)
	}
	if !f.exists("db-restore/"+applySite+"/db.mysql.sql") || !f.exists("db-dumps/"+applySite+"/db.mysql.sql") {
		t.Error("the dumps went while the site is there")
	}

	st := f.stage(SiteUnit(applySite))
	p := sitePlan(nil, []string{siteFiles, siteFiles + "/index.html", siteFiles + "/sub", siteFiles + "/sub/a.txt"})
	p.Strict, p.Final = &MetaWrite{Absent: true}, &MetaWrite{Absent: true}
	views, between := f.record()
	if err := st.Commit(p, between); err != nil {
		t.Fatal(err)
	}
	allSteps(t, views)
	if v := views["strict"]; v.hasMeta || !v.has(siteFiles+"/index.html") || !v.has(siteFiles+"/sub/a.txt") {
		t.Errorf("after strict: meta=%v, files present=%v/%v", v.hasMeta, v.has(siteFiles+"/index.html"), v.has(siteFiles+"/sub/a.txt"))
	}
	if f.exists(siteBase) {
		t.Error("the site folder is still there")
	}
	if !f.exists(sitesDirName) {
		t.Error("sites/ went with it")
	}
	for _, d := range []string{"db-restore/", "db-dumps/"} {
		if f.exists(d+applySite) || !f.exists(d+other+"/db.mysql.sql") {
			t.Errorf("%s: of the site that is gone %v, of another one %v", d, f.exists(d+applySite), f.exists(d+other))
		}
	}
	if left := f.stagingLeft(); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}
}

func TestCommitRefusesEscapes(t *testing.T) {
	o := ApplierOptions{StagingRel: applyStaging, Deny: []string{"cluster/cluster.json", "cluster/inbox", "tmp"}}
	site := SiteUnit(applySite)
	type row struct {
		name    string
		unit    string
		roots   []string                            // nil: the core unit's
		setup   func(t *testing.T, f *applyFixture) // nil: none
		atStage bool                                // the unit's roots already refuse it
		windows bool                                // refused on Windows only
		plan    func(t *testing.T, f *applyFixture, st *Staged) Plan
	}
	dirPlan := func(rel string) func(*testing.T, *applyFixture, *Staged) Plan {
		return func(*testing.T, *applyFixture, *Staged) Plan { return sitePlan([]Entry{dirEntry(rel)}, nil) }
	}
	idx := "domain-index/evil.example"
	rows := []row{
		{name: "dot-dot", unit: site, plan: dirPlan("../x")},
		{name: "absolute", unit: site, plan: dirPlan("/etc/x")},
		{name: "climbs out", unit: site, plan: dirPlan("sites/../../x")},
		// Windows takes a backslash for a separator; on unix it is an
		// ordinary name byte (TestCommitBackslashIsANameByteOnUnix).
		{name: "backslash", unit: site, windows: true, plan: dirPlan(siteFiles + `/a\b`)},
		{name: "another unit's path", unit: site, plan: dirPlan(otherFiles + "/evil")},
		// No root may hold, or lie in, a node-local path or the staging, so
		// no path of a unit can be one.
		{name: "a root holding a denied file", unit: "cluster-test", roots: []string{"cluster"}, atStage: true},
		{name: "a root below a denied folder", unit: "cluster-test", roots: []string{"cluster/inbox/x"}, atStage: true},
		{name: "a root holding the staging", unit: "cluster-test", roots: []string{"cluster/node"}, atStage: true},
		{name: "a root inside staging", unit: "cluster-test", roots: []string{applyStaging + "/x"}, atStage: true},
		// A cluster unit stays out of the core's areas.
		{name: "a cluster unit over a site's folder", unit: "account/x", roots: []string{siteBase}, atStage: true},
		{name: "a cluster unit over the salts", unit: "account/x", roots: []string{"analytics"}, atStage: true},
		{name: "a cluster unit in an index folder", unit: "account/x", roots: []string{idx}, atStage: true},
		{name: "a plain folder at an index path", unit: IndexUnit(idx), plan: func(t *testing.T, _ *applyFixture, st *Staged) Plan {
			b, _ := EncodeMeta(testMeta(func(m *Meta) { m.CustomDomains = []string{"evil.example"} }))
			return Plan{Unit: IndexUnit(idx), Entries: []Entry{{Path: idx, Type: EntryDir, Mode: 0o755},
				stageFile(t, st, idx+"/meta.json", string(b), applyT0, 0o644)}}
		}},
		{name: "a plain file at an index path", unit: IndexUnit(idx), plan: func(t *testing.T, _ *applyFixture, st *Staged) Plan {
			return Plan{Unit: IndexUnit(idx), Entries: []Entry{stageFile(t, st, idx, "x", applyT0, 0o644)}}
		}},
		{name: "a link outside files/", unit: SiteGitUnit(applySite), plan: func(*testing.T, *applyFixture, *Staged) Plan {
			return Plan{Unit: SiteGitUnit(applySite), Entries: []Entry{{Path: siteBase + "/git/x", Type: EntryLink, Target: "../files"}}}
		}},
		{name: "an index entry outside the index folders", unit: UnitZones, plan: func(*testing.T, *applyFixture, *Staged) Plan {
			return Plan{Unit: UnitZones, Entries: []Entry{{Path: "zones/x", Type: EntryIndex, Site: applySite}}}
		}},
		{name: "meta.json in Entries", unit: site, plan: func(_ *testing.T, f *applyFixture, _ *Staged) Plan {
			return sitePlan([]Entry{f.local(siteMetaRel)}, nil)
		}},
		{name: "the trust marker in Delete", unit: site, setup: func(_ *testing.T, f *applyFixture) {
			f.write(siteTrustRel, "", applyT0, 0o644)
		}, plan: func(*testing.T, *applyFixture, *Staged) Plan { return sitePlan(nil, []string{siteTrustRel}) }},
		{name: "an unstaged file that differs locally", unit: site, plan: func(_ *testing.T, f *applyFixture, _ *Staged) Plan {
			e := f.local(siteFiles + "/index.html")
			e.Mtime++
			return sitePlan([]Entry{dirEntry(siteFiles), e}, nil)
		}},
		{name: "a meta on a unit that is no site", unit: UnitZones, plan: func(t *testing.T, _ *applyFixture, _ *Staged) Plan {
			return Plan{Unit: UnitZones, Strict: metaWrite(t, testMeta(nil), applyT0)}
		}},
		{name: "a final meta that does not parse", unit: site, plan: func(*testing.T, *applyFixture, *Staged) Plan {
			p := sitePlan(nil, nil)
			p.Final = &MetaWrite{Bytes: []byte(`{"id":`), Mode: 0o644}
			return p
		}},
		{name: "a final meta of another site", unit: site, plan: func(t *testing.T, _ *applyFixture, _ *Staged) Plan {
			p := sitePlan(nil, nil)
			p.Final = metaWrite(t, testMeta(func(m *Meta) { m.ID = applyOther }), applyT0)
			return p
		}},
		{name: "a parent linked to another site's files", unit: site, setup: func(t *testing.T, f *applyFixture) {
			if runtime.GOOS == "windows" || !canSymlink(t) {
				t.Skip("needs symlinks")
			}
			if err := os.Symlink("../../"+applyOther+"/files", f.abs(siteFiles+"/sub")); err != nil {
				t.Fatal(err)
			}
		}, plan: func(t *testing.T, _ *applyFixture, st *Staged) Plan {
			return sitePlan([]Entry{stageFile(t, st, siteFiles+"/sub/x.txt", "x", applyT0, 0o644)}, nil)
		}},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			if r.windows && runtime.GOOS != "windows" {
				t.Skip("refused on Windows only")
			}
			f := newApplyFixture(t, o)
			f.writeMeta(testMeta(nil))
			f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
			f.writeMeta(testMeta(func(m *Meta) { m.ID, m.EditID = applyOther, applyOther }))
			f.write(otherFiles+"/b.txt", "b", applyT0, 0o644)
			f.write("cluster/cluster.json", "{}", applyT0, 0o600)
			f.write("zones/z.json", "{}", applyT0, 0o644)
			if r.setup != nil {
				r.setup(t, f)
			}
			roots := r.roots
			if roots == nil {
				var ok bool
				if roots, ok = CoreUnitRoots(r.unit); !ok {
					t.Fatalf("no core unit %s", r.unit)
				}
			}
			before := f.take()
			st, err := f.a.Stage(r.unit, roots)
			if r.atStage {
				if !errors.Is(err, ErrApplyRefused) {
					t.Fatalf("Stage = %v, want ErrApplyRefused", err)
				}
			} else {
				if err != nil {
					t.Fatal(err)
				}
				stageFile(t, st, roots[len(roots)-1]+"/ok", "ok", applyT0, 0o644)
				if err := st.Commit(r.plan(t, f, st), nil); !errors.Is(err, ErrApplyRefused) {
					t.Fatalf("Commit = %v, want ErrApplyRefused", err)
				}
			}
			if d := storetest.Diff(before, f.take()); len(d) != 0 {
				t.Errorf("the tree changed: %v", d)
			}
			if left := f.stagingLeft(); len(left) != 0 {
				t.Errorf("staging left behind: %v", left)
			}
		})
	}
}

// On unix a backslash is an ordinary name byte, as the writer's file
// system holds it: a plan naming one commits the file under exactly that
// name. Windows refuses it (TestCommitRefusesEscapes).
func TestCommitBackslashIsANameByteOnUnix(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("a backslash is a separator on Windows")
	}
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	st := f.stage(SiteUnit(applySite))
	rel := siteFiles + `/a\b.html`
	e := stageFile(t, st, rel, "back", applyT0, 0o644)
	if err := st.Commit(sitePlan([]Entry{dirEntry(siteFiles), e}, nil), nil); err != nil {
		t.Fatalf("Commit = %v", err)
	}
	names, err := os.ReadDir(f.abs(siteFiles))
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(names, func(d os.DirEntry) bool { return d.Name() == `a\b.html` }) || f.read(rel) != "back" {
		t.Fatalf("files/ holds %v", names)
	}
}

func TestCommitReplicatesMetadata(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	unit := SiteUnit(applySite)
	st := f.stage(unit)
	mt := time.Unix(1_700_000_000, 123_456_700) // whole 100 ns: exact on NTFS too
	data := stageFile(t, st, siteFiles+"/a/data.bin", "data", mt, 0o640)
	entries := []Entry{dirEntry(siteFiles), {Path: siteFiles + "/a", Type: EntryDir, Mode: 0o750}, data}
	links := runtime.GOOS != "windows" && canSymlink(t)
	if links {
		entries = append(entries, Entry{Path: siteFiles + "/l", Type: EntryLink, Target: "a/data.bin", Mode: 0o777})
	}
	metaT := time.Unix(1_700_000_100, 0)
	final := metaWrite(t, testMeta(nil), metaT)
	final.Mode = 0o600
	p := sitePlan(entries, nil)
	p.Final = final
	if err := st.Commit(p, nil); err != nil {
		t.Fatal(err)
	}

	for rel, want := range map[string]time.Time{data.Path: mt, siteMetaRel: metaT} {
		fi, err := os.Lstat(f.abs(rel))
		if err != nil {
			t.Fatal(err)
		}
		if fi.ModTime().UnixNano() != want.UnixNano() {
			t.Errorf("%s: mtime %d, want %d", rel, fi.ModTime().UnixNano(), want.UnixNano())
		}
	}
	if runtime.GOOS != "windows" {
		for rel, want := range map[string]os.FileMode{data.Path: 0o640, siteFiles + "/a": 0o750, siteFiles: 0o755, siteMetaRel: 0o600} {
			fi, err := os.Lstat(f.abs(rel))
			if err != nil {
				t.Fatal(err)
			}
			if fi.Mode().Perm() != want {
				t.Errorf("%s: mode %o, want %o", rel, fi.Mode().Perm(), want)
			}
		}
		// The applied unit lists exactly as planned.
		root := openDataRoot(t, f.dir)
		m, err := WalkUnit(root, unit, []string{siteFiles}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(m.Entries, entries) {
			t.Errorf("manifest after the apply:\n got %+v\nwant %+v", m.Entries, entries)
		}
	}
	if links {
		if got, err := os.Readlink(f.abs(siteFiles + "/l")); err != nil || got != "a/data.bin" {
			t.Errorf("link target = %q, %v", got, err)
		}
	}

	// Index links, made by the follower itself, resolve to the named site.
	idx := map[string]string{"edit-index/" + applyEdit: "../sites/" + applySite, "path-index/host.example/a+b": "../../sites/" + applySite}
	for rel := range idx {
		for range 2 { // the second commit finds the link in place
			st := f.stage(IndexUnit(rel))
			if err := st.Commit(Plan{Unit: IndexUnit(rel), Entries: []Entry{{Path: rel, Type: EntryIndex, Site: applySite}}}, nil); err != nil {
				t.Fatalf("%s: %v", rel, err)
			}
		}
		m, err := WalkUnit(openDataRoot(t, f.dir), IndexUnit(rel), []string{rel}, nil)
		if err != nil || len(m.Entries) != 1 || m.Entries[0].Type != EntryIndex || m.Entries[0].Site != applySite {
			t.Errorf("%s: manifest %+v, %v", rel, m, err)
		}
	}
	s, err := NewFollower(f.dir, "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	if site, err := s.ByEditID(applyEdit); err != nil || site.ViewID != applySite {
		t.Errorf("ByEditID = %v, %v", site, err)
	}
	if site, err := s.siteAtLink("host.example/a/b"); err != nil || site.ViewID != applySite {
		t.Errorf("path index = %v, %v", site, err)
	}
	if runtime.GOOS != "windows" {
		for rel, want := range idx {
			if got, err := os.Readlink(f.abs(rel)); err != nil || got != want {
				t.Errorf("%s -> %q (%v), want %q", rel, got, err, want)
			}
		}
	}
}

func TestCommitTypeChanges(t *testing.T) {
	links := runtime.GOOS != "windows" && canSymlink(t)
	t.Run("file, dir, link", func(t *testing.T) {
		f := newApplyFixture(t, applyOptions())
		f.writeMeta(testMeta(nil))
		f.write(siteFiles+"/a", "a", applyT0, 0o644)
		f.write(siteFiles+"/b/x", "x", applyT0, 0o644)
		f.write(siteFiles+"/c", "c", applyT0, 0o644)

		st := f.stage(SiteUnit(applySite))
		entries := []Entry{dirEntry(siteFiles), dirEntry(siteFiles + "/a"),
			stageFile(t, st, siteFiles+"/a/y", "y", applyT0, 0o644),
			stageFile(t, st, siteFiles+"/b", "b", applyT0, 0o644)}
		if links {
			entries = append(entries, Entry{Path: siteFiles + "/c", Type: EntryLink, Target: "a/y", Mode: 0o777})
		} else {
			entries = append(entries, f.local(siteFiles+"/c"))
		}
		if err := st.Commit(sitePlan(entries, []string{siteFiles + "/b/x"}), nil); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(f.abs(siteFiles + "/a")); err != nil || !fi.IsDir() {
			t.Errorf("a: %v, %v", fi, err)
		}
		if got := f.read(siteFiles + "/a/y"); got != "y" {
			t.Errorf("a/y = %q", got)
		}
		if fi, err := os.Lstat(f.abs(siteFiles + "/b")); err != nil || !fi.Mode().IsRegular() || f.read(siteFiles+"/b") != "b" {
			t.Errorf("b: %v, %v", fi, err)
		}
		if links {
			if got, err := os.Readlink(f.abs(siteFiles + "/c")); err != nil || got != "a/y" {
				t.Errorf("c -> %q, %v", got, err)
			}
		}
	})
	t.Run("never through a link", func(t *testing.T) {
		if !links {
			t.Skip("needs symlinks")
		}
		f := newApplyFixture(t, applyOptions())
		f.writeMeta(testMeta(nil))
		f.write(otherFiles+"/x", "theirs", applyT0, 0o644)
		f.write(otherFiles+"/keep.txt", "theirs", applyT0, 0o644)
		f.write(siteFiles+"/sub/x", "mine", applyT0, 0o644)
		if err := os.Symlink("../../"+applyOther+"/files", f.abs(siteFiles+"/l")); err != nil {
			t.Fatal(err)
		}
		// l: a link to the other site becomes a folder; sub: a folder becomes
		// that link, and its old file is deleted after it changed.
		st := f.stage(SiteUnit(applySite))
		entries := []Entry{dirEntry(siteFiles), dirEntry(siteFiles + "/l"),
			{Path: siteFiles + "/sub", Type: EntryLink, Target: "../../" + applyOther + "/files", Mode: 0o777}}
		if err := st.Commit(sitePlan(entries, []string{siteFiles + "/sub/x"}), nil); err != nil {
			t.Fatal(err)
		}
		for _, rel := range []string{otherFiles + "/x", otherFiles + "/keep.txt"} {
			if !f.exists(rel) {
				t.Errorf("%s went through a link", rel)
			}
		}
		if fi, err := os.Lstat(f.abs(siteFiles + "/l")); err != nil || !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0 {
			t.Errorf("l: %v, %v", fi, err)
		}
	})
}

// resumeFixture builds the same site every time, and a plan for it:
//   - "password": a protected, untrusted site whose password goes off, which
//     is trusted, and whose files change;
//   - "types": folders that become a file and (with symlinks) a link, each
//     with its old file deleted below it.
func resumeFixture(t *testing.T, kind string) (*applyFixture, func(st *Staged) Plan) {
	f := newApplyFixture(t, applyOptions())
	t1, t2 := applyT0.Add(time.Hour), applyT0.Add(2*time.Hour)
	f.write(siteFiles+"/keep.txt", "keep", applyT0, 0o644)
	if kind == "types" {
		links := runtime.GOOS != "windows" && canSymlink(t)
		f.writeMeta(testMeta(nil))
		f.write(siteFiles+"/b/x", "x", applyT0, 0o644)
		if links {
			f.write(siteFiles+"/c/y", "y", applyT0, 0o644)
		}
		return f, func(st *Staged) Plan {
			entries := []Entry{dirEntry(siteFiles), stageFile(t, st, siteFiles+"/b", "b", t1, 0o644), f.local(siteFiles + "/keep.txt")}
			del := []string{siteFiles + "/b/x"}
			if links {
				entries = append(entries, Entry{Path: siteFiles + "/c", Type: EntryLink, Target: "keep.txt", Mode: 0o777})
				del = append(del, siteFiles+"/c/y")
			}
			p := sitePlan(entries, del)
			p.Final = metaWrite(t, testMeta(func(m *Meta) { m.Name = "final" }), t2)
			return p
		}
	}
	f.writeMeta(protectedMeta(nil))
	f.write(siteFiles+"/index.html", "<h1>old</h1>", applyT0, 0o644)
	f.write(siteFiles+"/private.html", "private", applyT0, 0o600)
	return f, func(st *Staged) Plan {
		p := sitePlan([]Entry{
			dirEntry(siteFiles),
			stageFile(t, st, siteFiles+"/index.html", "<h1>new</h1>", t1, 0o644),
			f.local(siteFiles + "/keep.txt"),
			{Path: siteFiles + "/new", Type: EntryDir, Mode: 0o750},
			stageFile(t, st, siteFiles+"/new/page.html", "page", t1, 0o640),
		}, []string{siteFiles + "/private.html"})
		p.Strict = metaWrite(t, protectedMeta(nil), t1)
		p.Final = metaWrite(t, testMeta(func(m *Meta) { m.Name = "final" }), t2)
		p.Trust = &Entry{Path: siteTrustRel, Type: EntryFile, Mtime: t2.UnixNano(), Mode: 0o644}
		return p
	}
}

func TestResumeAfterCrashAtEachStep(t *testing.T) {
	for _, kind := range []string{"password", "types"} {
		t.Run(kind, func(t *testing.T) { resumeAtEachStep(t, kind) })
	}
}

func resumeAtEachStep(t *testing.T, kind string) {
	unit := SiteUnit(applySite)
	ref, plan := resumeFixture(t, kind)
	st := ref.stage(unit)
	if err := st.Commit(plan(st), nil); err != nil {
		t.Fatal(err)
	}
	want := ref.take()

	for _, step := range applySteps {
		t.Run(step, func(t *testing.T) {
			f, plan := resumeFixture(t, kind)
			st := f.stage(unit)
			err := st.Commit(plan(st), func(s string) error {
				if s == step {
					return errCrash
				}
				return nil
			})
			if !errors.Is(err, errCrash) {
				t.Fatalf("Commit = %v, want the crash", err)
			}
			units, err := f.open(applyOptions()).Resume()
			if err != nil || !slices.Equal(units, []string{unit}) {
				t.Fatalf("Resume = %v, %v", units, err)
			}
			if d := storetest.Diff(want, f.take()); len(d) != 0 {
				t.Errorf("resumed tree differs from one full commit: %v", d)
			}
			if left := f.stagingLeft(); len(left) != 0 {
				t.Errorf("staging left behind: %v", left)
			}
		})
	}
}

func TestResumeDiscardsStagingWithoutPlan(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
	before := f.take()
	st := f.stage(SiteUnit(applySite))
	stageFile(t, st, siteFiles+"/index.html", "<h1>new</h1>", applyT0, 0o644)
	stageFile(t, st, siteFiles+"/new.html", "new", applyT0, 0o644)

	units, err := f.open(applyOptions()).Resume()
	if err != nil || len(units) != 0 {
		t.Fatalf("Resume = %v, %v", units, err)
	}
	if d := storetest.Diff(before, f.take()); len(d) != 0 {
		t.Errorf("the tree changed: %v", d)
	}
	if left := f.stagingLeft(); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}
}

func TestCommitDiskErrorLeavesPlanForResume(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
	strict := metaWrite(t, protectedMeta(nil), applyT0.Add(time.Minute))
	final := metaWrite(t, protectedMeta(func(m *Meta) { m.Name = "final" }), applyT0.Add(2*time.Minute))

	unit := SiteUnit(applySite)
	st := f.stage(unit)
	priv := stageFile(t, st, siteFiles+"/private.html", "private", applyT0, 0o644)
	p := sitePlan([]Entry{dirEntry(siteFiles), f.local(siteFiles + "/index.html"), priv}, nil)
	p.Strict, p.Final = strict, final

	orig := applyRename
	t.Cleanup(func() { applyRename = orig })
	errDiskFull := errors.New("no space left on device")
	applyRename = func(r *os.Root, from, to string) error {
		if strings.HasPrefix(to, siteFiles+"/") {
			return errDiskFull
		}
		return orig(r, from, to)
	}
	if err := st.Commit(p, nil); !errors.Is(err, errDiskFull) {
		t.Fatalf("Commit = %v, want the disk error", err)
	}
	if got := f.read(siteMetaRel); got != string(strict.Bytes) {
		t.Errorf("meta after the failed commit is not Strict's:\n%s", got)
	}
	if f.exists(priv.Path) {
		t.Error("the private file arrived")
	}
	plans, _ := filepath.Glob(filepath.Join(f.abs(applyStaging), "*", "plan.json"))
	if len(plans) != 1 {
		t.Fatalf("plan.json files left: %v", plans)
	}

	applyRename = orig
	units, err := f.a.Resume()
	if err != nil || !slices.Equal(units, []string{unit}) {
		t.Fatalf("Resume = %v, %v", units, err)
	}
	if got := f.read(siteMetaRel); got != string(final.Bytes) {
		t.Errorf("meta after Resume is not Final's:\n%s", got)
	}
	if f.read(priv.Path) != "private" {
		t.Error("the private file is not there after Resume")
	}
	if left := f.stagingLeft(); len(left) != 0 {
		t.Errorf("staging left behind: %v", left)
	}
}

func TestStageFileAndBasis(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
	unit := SiteUnit(applySite)
	st := f.stage(unit)

	b, err := st.Basis(siteFiles + "/index.html")
	if err != nil || b == nil {
		t.Fatalf("Basis = %v, %v", b, err)
	}
	got, _ := io.ReadAll(b)
	if string(got) != "<h1>hi</h1>" {
		t.Errorf("basis = %q", got)
	}
	if _, err := b.Write([]byte("x")); err == nil {
		t.Error("the basis is writable")
	}
	b.Close()
	for _, none := range []string{siteFiles + "/missing.html", siteFiles} {
		if b, err := st.Basis(none); b != nil || err != nil {
			t.Errorf("Basis(%s) = %v, %v, want nil, nil", none, b, err)
		}
	}
	for _, bad := range []string{"../x", "", siteFiles + "/", siteMetaRel, siteTrustRel, otherFiles + "/x", applyStaging + "/x", "cluster/cluster.json"} {
		if w, err := st.File(bad); !errors.Is(err, ErrApplyRefused) {
			t.Errorf("File(%q) = %v, %v", bad, w, err)
		}
		if r, err := st.Basis(bad); !errors.Is(err, ErrApplyRefused) {
			t.Errorf("Basis(%q) = %v, %v", bad, r, err)
		}
	}

	stageFile(t, st, siteFiles+"/x", "x", applyT0, 0o644)
	if left := f.stagingLeft(); len(left) != 1 {
		t.Fatalf("staging = %v", left)
	}
	st2 := f.stage(unit)
	if left := f.stagingLeft(); len(left) != 1 {
		t.Errorf("a second Stage kept the first: %v", left)
	}
	if _, err := st.File(siteFiles + "/y"); err == nil {
		t.Error("the discarded staging still takes files")
	}
	p := sitePlan(nil, nil)
	p.Final = metaWrite(t, testMeta(func(m *Meta) { m.Name = "stale" }), applyT0)
	if err := st.Commit(p, nil); err == nil {
		t.Error("the discarded staging committed")
	}
	if m, _ := f.meta(); m.Name == "stale" {
		t.Error("the discarded staging wrote the meta")
	}
	if err := st2.Discard(); err != nil {
		t.Fatal(err)
	}
	if left := f.stagingLeft(); len(left) != 0 {
		t.Errorf("Discard left %v", left)
	}

	for _, c := range []struct {
		unit  string
		roots []string
	}{
		{unit, []string{"zones"}},                    // a core unit with roots that are not its own
		{"site/NOT-AN-ID", []string{"sites/x"}},      // a malformed core name
		{"x", []string{"cluster/node/journal"}},      // a node-local root
		{"x", []string{"../x"}},                      // an unclean root
		{"x", nil},                                   // no roots
		{"", []string{"zones"}},                      // no name
		{"account/x", []string{applyStaging + "/y"}}, // staging as a root
		{"account/x", []string{"cluster"}},           // a root holding node-local paths
		{"account/x", []string{siteBase}},            // a cluster unit over a site
		{"account/x", []string{"edit-index"}},        // a cluster unit over an index folder
		{"account/x", []string{".secret"}},           // a cluster unit over a core file
	} {
		if _, err := f.a.Stage(c.unit, c.roots); !errors.Is(err, ErrApplyRefused) {
			t.Errorf("Stage(%q, %v) = %v", c.unit, c.roots, err)
		}
	}
	// The cluster's own units (ee/cluster/units) stage.
	for unit, roots := range map[string][]string{
		"account/x": {"accounts/x"}, "account-index/email/a.b": {"account-index/email/a.b"},
		"ownership": {"ownership"}, "billing-events": {"billing-events"}, "license": {"license"},
		"container-limits": {"containers/limits.json"}, "cluster-ca": {"cluster/ca"}, "cluster-id": {"cluster/id"},
	} {
		st, err := f.a.Stage(unit, roots)
		if err != nil {
			t.Errorf("Stage(%q, %v) = %v", unit, roots, err)
			continue
		}
		st.Discard()
	}
}

func TestOpenApplierRefusesBadOptions(t *testing.T) {
	for _, o := range []ApplierOptions{
		{StagingRel: ""},
		{StagingRel: "../staging"},
		{StagingRel: "cluster/node/staging", Deny: []string{"/abs"}},
	} {
		if a, err := OpenApplier(t.TempDir(), o); err == nil {
			a.Close()
			t.Errorf("OpenApplier(%+v) accepted", o)
		}
	}
}

// A folder the writer keeps read-only still takes its files on a follower
// that is not root, and ends with its own mode.
func TestCommitReadOnlyFolderTakesItsFiles(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("folder modes are unix")
	}
	f := newApplyFixture(t, applyOptions())
	ro := siteFiles + "/ro"
	t.Cleanup(func() { os.Chmod(f.abs(ro), 0o755) }) // so TempDir can remove it
	st := f.stage(SiteUnit(applySite))
	p := sitePlan([]Entry{dirEntry(siteFiles), {Path: ro, Type: EntryDir, Mode: 0o555},
		stageFile(t, st, ro+"/a.txt", "a", applyT0, 0o444)}, nil)
	p.Final = metaWrite(t, testMeta(nil), applyT0)
	if err := st.Commit(p, nil); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Lstat(f.abs(ro)); err != nil || fi.Mode().Perm() != 0o555 {
		t.Errorf("ro: %v, %v", fi, err)
	}
	if f.read(ro+"/a.txt") != "a" {
		t.Error("the file is not in the read-only folder")
	}
}

// Read-only folders on a follower that is not root (the product runs as an
// ordinary user): removals, type changes and the trust marker all get
// through them, and the folders end with their own modes. As root these
// pass trivially; the Linux run as uid 1000 is the one that counts.
func TestCommitThroughReadOnlyFolders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("folder modes are unix")
	}
	unit := SiteUnit(applySite)
	ro := siteFiles + "/ro"
	// seed applies a site whose files/ro is 0555 and holds a.txt, and
	// ro/sub, also 0555, holding b.txt.
	seed := func(t *testing.T) *applyFixture {
		f := newApplyFixture(t, applyOptions())
		st := f.stage(unit)
		p := sitePlan([]Entry{dirEntry(siteFiles),
			{Path: ro, Type: EntryDir, Mode: 0o555}, stageFile(t, st, ro+"/a.txt", "a", applyT0, 0o644),
			{Path: ro + "/sub", Type: EntryDir, Mode: 0o555}, stageFile(t, st, ro+"/sub/b.txt", "b", applyT0, 0o644)}, nil)
		p.Final = metaWrite(t, testMeta(nil), applyT0)
		if err := st.Commit(p, nil); err != nil {
			t.Fatal(err)
		}
		return f
	}
	commit := func(t *testing.T, f *applyFixture, p Plan, st *Staged) {
		t.Helper()
		p.Final = metaWrite(t, testMeta(func(m *Meta) { m.Name = "second" }), applyT0)
		if err := st.Commit(p, nil); err != nil {
			t.Fatalf("Commit as uid %d: %v", os.Getuid(), err)
		}
		if m, _ := f.meta(); m.Name != "second" {
			t.Error("the final meta did not land")
		}
	}
	t.Run("deletions below read-only folders", func(t *testing.T) {
		f := seed(t)
		st := f.stage(unit)
		commit(t, f, sitePlan([]Entry{dirEntry(siteFiles)}, []string{ro + "/sub/b.txt", ro + "/sub", ro + "/a.txt", ro}), st)
		if f.exists(ro) {
			t.Error("ro is still there")
		}
	})
	t.Run("a file deleted, its read-only folder kept", func(t *testing.T) {
		f := seed(t)
		st := f.stage(unit)
		commit(t, f, sitePlan([]Entry{dirEntry(siteFiles), {Path: ro, Type: EntryDir, Mode: 0o555},
			{Path: ro + "/sub", Type: EntryDir, Mode: 0o555}, f.local(ro + "/sub/b.txt")}, []string{ro + "/a.txt"}), st)
		if f.exists(ro + "/a.txt") {
			t.Error("a.txt is still there")
		}
		if fi, err := os.Lstat(f.abs(ro)); err != nil || fi.Mode().Perm() != 0o555 {
			t.Errorf("ro: %v, %v", fi, err)
		}
	})
	t.Run("a read-only tree becomes a file", func(t *testing.T) {
		f := seed(t)
		st := f.stage(unit)
		commit(t, f, sitePlan([]Entry{dirEntry(siteFiles), stageFile(t, st, ro, "now a file", applyT0, 0o644)},
			[]string{ro + "/sub/b.txt", ro + "/sub", ro + "/a.txt"}), st)
		if fi, err := os.Lstat(f.abs(ro)); err != nil || !fi.Mode().IsRegular() || f.read(ro) != "now a file" {
			t.Errorf("ro: %v, %v", fi, err)
		}
	})
	t.Run("untrust and lock with a read-only files/", func(t *testing.T) {
		f := newApplyFixture(t, applyOptions())
		f.writeMeta(testMeta(nil))
		f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
		f.write(siteTrustRel, "", applyT0, 0o644)
		if err := os.Chmod(f.abs(siteFiles), 0o555); err != nil {
			t.Fatal(err)
		}
		st := f.stage(unit)
		locked := metaWrite(t, testMeta(func(m *Meta) { m.Locked = &SiteLock{At: applyT0, By: "operator"} }), applyT0)
		p := sitePlan([]Entry{{Path: siteFiles, Type: EntryDir, Mode: 0o555}, f.local(siteFiles + "/index.html")}, nil)
		p.Untrust, p.Strict, p.Final = true, locked, locked
		if err := st.Commit(p, nil); err != nil {
			t.Fatalf("Commit as uid %d: %v", os.Getuid(), err)
		}
		if m, _ := f.meta(); m.Locked == nil {
			t.Error("the lock did not land")
		}
		if f.exists(siteTrustRel) {
			t.Error("the marker is still there")
		}
		if fi, _ := os.Lstat(f.abs(siteFiles)); fi.Mode().Perm() != 0o555 {
			t.Errorf("files/ mode %o", fi.Mode().Perm())
		}
	})
	t.Run("tighten only, with a read-only files/", func(t *testing.T) {
		f := newApplyFixture(t, applyOptions())
		f.writeMeta(testMeta(nil))
		f.write(siteTrustRel, "", applyT0, 0o644)
		if err := os.Chmod(f.abs(siteFiles), 0o555); err != nil {
			t.Fatal(err)
		}
		st := f.stage(unit)
		p := sitePlan(nil, nil)
		p.Untrust = true
		if err := st.Commit(p, nil); err != nil {
			t.Fatalf("Commit as uid %d: %v", os.Getuid(), err)
		}
		if f.exists(siteTrustRel) {
			t.Error("the marker is still there")
		}
		if fi, _ := os.Lstat(f.abs(siteFiles)); fi.Mode().Perm() != 0o555 {
			t.Errorf("files/ mode %o after the tighten", fi.Mode().Perm())
		}
	})
	t.Run("trust into a read-only files/", func(t *testing.T) {
		f := newApplyFixture(t, applyOptions())
		st := f.stage(unit)
		p := sitePlan([]Entry{{Path: siteFiles, Type: EntryDir, Mode: 0o555}}, nil)
		p.Final = metaWrite(t, testMeta(nil), applyT0)
		p.Trust = &Entry{Path: siteTrustRel, Type: EntryFile, Mtime: applyT0.UnixNano(), Mode: 0o644}
		if err := st.Commit(p, nil); err != nil {
			t.Fatalf("Commit as uid %d: %v", os.Getuid(), err)
		}
		if !f.exists(siteTrustRel) {
			t.Error("no marker")
		}
		if fi, _ := os.Lstat(f.abs(siteFiles)); fi.Mode().Perm() != 0o555 {
			t.Errorf("files/ mode %o", fi.Mode().Perm())
		}
	})
}

// Each tightening of the strict step is attempted whatever came
// of the other, and the plan stays for Resume.
func TestStrictStepTightensIndependently(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	f.write(siteFiles+"/index.html", "<h1>hi</h1>", applyT0, 0o644)
	f.write(siteTrustRel, "", applyT0, 0o644)
	unit := SiteUnit(applySite)
	st := f.stage(unit)
	locked := metaWrite(t, testMeta(func(m *Meta) { m.Locked = &SiteLock{At: applyT0, By: "operator"} }), applyT0)
	p := sitePlan([]Entry{dirEntry(siteFiles), f.local(siteFiles + "/index.html")}, nil)
	p.Untrust, p.Strict, p.Final = true, locked, locked

	orig := applyRename
	t.Cleanup(func() { applyRename = orig })
	errDisk := errors.New("input/output error")
	applyRename = func(r *os.Root, from, to string) error {
		if to == siteMetaRel {
			return errDisk
		}
		return orig(r, from, to)
	}
	if err := st.Commit(p, nil); !errors.Is(err, errDisk) {
		t.Fatalf("Commit = %v, want the meta's error", err)
	}
	if f.exists(siteTrustRel) {
		t.Error("a failed meta write kept the marker removal from happening")
	}
	applyRename = orig
	if units, err := f.a.Resume(); err != nil || !slices.Equal(units, []string{unit}) {
		t.Fatalf("Resume = %v, %v", units, err)
	}
	if m, _ := f.meta(); m.Locked == nil {
		t.Error("the lock did not land on Resume")
	}
}

// The other way round: a marker removal that fails never keeps the lock
// out. As a user other than root, a files/ its owner cannot search fails
// the marker's Lstat.
func TestStrictStepLocksWhenUntrustFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("folder modes are unix")
	}
	f := newApplyFixture(t, applyOptions())
	f.writeMeta(testMeta(nil))
	f.write(siteTrustRel, "", applyT0, 0o644)
	if err := os.Chmod(f.abs(siteFiles), 0o600); err != nil {
		t.Fatal(err)
	}
	st := f.stage(SiteUnit(applySite))
	p := sitePlan(nil, nil)
	p.Untrust = true
	p.Strict = metaWrite(t, testMeta(func(m *Meta) { m.Locked = &SiteLock{At: applyT0, By: "operator"} }), applyT0)
	err := st.Commit(p, nil)
	if m, _ := f.meta(); m.Locked == nil {
		t.Errorf("the lock did not land (Commit = %v)", err)
	}
	if err == nil {
		os.Chmod(f.abs(siteFiles), 0o755)
		if f.exists(siteTrustRel) {
			t.Error("Commit succeeded and the marker is still there")
		}
	}
}

// A folder another unit removed has nothing left to flush.
func TestSyncDirToleratesAGoneFolder(t *testing.T) {
	root := openDataRoot(t, t.TempDir())
	if err := syncDir(root, "gone/away"); err != nil {
		t.Errorf("syncDir = %v", err)
	}
	a := &Applier{root: root}
	if err := a.syncDirs(map[string]bool{"gone": true, ".": true}); err != nil {
		t.Errorf("syncDirs = %v", err)
	}
}

// Every byte the applier puts in place is the staged copy's.
func TestCommitMovesTheStagedBytes(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	st := f.stage(SiteUnit(applySite))
	big := bytes.Repeat([]byte("0123456789"), 100_000)
	e := stageFile(t, st, siteFiles+"/big.bin", string(big), applyT0, 0o644)
	p := sitePlan([]Entry{dirEntry(siteFiles), e}, nil)
	p.Final = metaWrite(t, testMeta(nil), applyT0)
	if err := st.Commit(p, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.read(e.Path); got != string(big) {
		t.Errorf("content differs (%d bytes)", len(got))
	}
	// A staged copy shorter than its entry is refused.
	st = f.stage(SiteUnit(applySite))
	short := stageFile(t, st, siteFiles+"/short.bin", "abc", applyT0, 0o644)
	short.Size = 4
	if err := st.Commit(sitePlan([]Entry{dirEntry(siteFiles), short}, nil), nil); !errors.Is(err, ErrApplyRefused) {
		t.Errorf("a staged copy of the wrong size: %v", err)
	}
}

// Adopt moves a file the caller fetched into a scratch folder of its own
// below the staging into the unit's staging, as the staged copy of an entry.
func TestStagedAdopt(t *testing.T) {
	f := newApplyFixture(t, applyOptions())
	scratch := applyStaging + "/fetch-test"
	if err := os.MkdirAll(f.abs(scratch), 0o700); err != nil {
		t.Fatal(err)
	}
	put := func(name, content string) string {
		t.Helper()
		rel := scratch + "/" + name
		if err := os.WriteFile(f.abs(rel), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return rel
	}
	st := f.stage(SiteUnit(applySite))
	src := put("f-0", "adopted bytes")
	if err := st.Adopt(siteFiles+"/new.html", src); err != nil {
		t.Fatal(err)
	}
	if f.exists(src) {
		t.Error("the scratch copy is still there")
	}
	e := Entry{Path: siteFiles + "/new.html", Type: EntryFile, Size: int64(len("adopted bytes")), Mtime: applyT0.UnixNano(), Mode: 0o644}
	p := sitePlan([]Entry{dirEntry(siteFiles), e}, nil)
	p.Final = metaWrite(t, testMeta(nil), applyT0)
	if err := st.Commit(p, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.read(e.Path); got != "adopted bytes" {
		t.Fatalf("content = %q", got)
	}

	// The plan's validations still hold: an adopted copy of another size
	// than its entry is refused.
	st = f.stage(SiteUnit(applySite))
	if err := st.Adopt(siteFiles+"/short.bin", put("f-1", "abc")); err != nil {
		t.Fatal(err)
	}
	short := Entry{Path: siteFiles + "/short.bin", Type: EntryFile, Size: 4, Mtime: applyT0.UnixNano(), Mode: 0o644}
	if err := st.Commit(sitePlan([]Entry{dirEntry(siteFiles), short}, nil), nil); !errors.Is(err, ErrApplyRefused) {
		t.Errorf("an adopted copy of the wrong size: %v", err)
	}

	// Refusals: what may not be staged, and what may not be adopted.
	st = f.stage(SiteUnit(applySite))
	if err := os.MkdirAll(f.abs(scratch+"/dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	ok := put("f-2", "x")
	for _, c := range []struct{ rel, src string }{
		{siteMetaRel, ok},                 // a site's meta moves only by the meta steps
		{siteTrustRel, ok},                // and so does its trust marker
		{otherFiles + "/x", ok},           // another unit's path
		{"../x", ok},                      // not clean
		{siteFiles + "/x", "tmp/x"},       // a source outside the staging
		{siteFiles + "/x", siteFiles},     // a source inside a unit
		{siteFiles + "/x", st.dir + "/x"}, // a source inside a unit's staging
		{siteFiles + "/x", scratch + "/dir"},
		{siteFiles + "/x", "../" + ok},
	} {
		if err := st.Adopt(c.rel, c.src); !errors.Is(err, ErrApplyRefused) {
			t.Errorf("Adopt(%q, %q) = %v", c.rel, c.src, err)
		}
	}
	if err := st.Adopt(siteFiles+"/x", scratch+"/missing"); err == nil {
		t.Error("a missing source was adopted")
	}
	if !f.exists(ok) {
		t.Error("a refused adoption moved its source")
	}
	if canSymlink(t) {
		// never through a link: a scratch folder that is a link to elsewhere,
		// or a source that is a link
		if err := os.Symlink(f.abs(scratch), f.abs(applyStaging+"/fetch-link")); err != nil {
			t.Fatal(err)
		}
		if err := st.Adopt(siteFiles+"/x", applyStaging+"/fetch-link/f-2"); !errors.Is(err, ErrApplyRefused) {
			t.Errorf("Adopt through a link = %v", err)
		}
		if err := os.Symlink(f.abs(ok), f.abs(scratch+"/link")); err != nil {
			t.Fatal(err)
		}
		if err := st.Adopt(siteFiles+"/x", scratch+"/link"); !errors.Is(err, ErrApplyRefused) {
			t.Errorf("Adopt of a link = %v", err)
		}
	}
	if err := st.Discard(); err != nil {
		t.Fatal(err)
	}
	if err := st.Adopt(siteFiles+"/x", ok); err == nil {
		t.Error("a discarded staging adopted a file")
	}
}
