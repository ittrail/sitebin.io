//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// writeSegment writes a journal segment of epoch below dir's journal
// folder holding recs, one line each.
func writeSegment(t *testing.T, dir string, epoch, first uint64, recs []journal.Record) {
	t.Helper()
	jdir := abs(dir, units.JournalDir)
	if err := os.MkdirAll(jdir, 0o700); err != nil {
		t.Fatal(err)
	}
	var b bytes.Buffer
	for _, r := range recs {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		b.Write(line)
		b.WriteByte('\n')
	}
	name := fmt.Sprintf("%020d-%020d.jsonl", epoch, first)
	if err := os.WriteFile(filepath.Join(jdir, name), b.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

// recs makes records for seq -> unit, each at the time at gives it.
func recs(at func(seq uint64) time.Time, seqUnits ...any) []journal.Record {
	var out []journal.Record
	for i := 0; i < len(seqUnits); i += 2 {
		s := uint64(seqUnits[i].(int))
		out = append(out, journal.Record{Seq: s, Unit: seqUnits[i+1].(string), Time: at(s).UnixMilli()})
	}
	return out
}

// takenFrom is a state at epoch, taken from (from, seq) by a promotion.
func takenFrom(epoch, from, seq uint64) State {
	return State{Epoch: epoch, History: []EpochEntry{{Epoch: epoch, Kind: KindPromote, FromEpoch: from, FromSeq: seq, At: time.Now()}}}
}

// switchedFrom is a state at epoch, taken from (from, seq) by a switchover.
func switchedFrom(epoch, from, seq uint64) State {
	return State{Epoch: epoch, History: []EpochEntry{{Epoch: epoch, Kind: KindSwitchover, FromEpoch: from, FromSeq: seq, At: time.Now()}}}
}

// asideStore is a data folder with a store over it.
func asideStore(t *testing.T) (string, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.New(dir, "sitebin.example", 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return dir, st
}

// liveExceptCluster is the snapshot of a data folder without cluster/.
func liveExceptCluster(t *testing.T, dir string) storetest.Snapshot {
	t.Helper()
	return storetest.Take(t, dir, storetest.Options{Skip: func(rel string, _ bool) bool {
		return rel == "cluster" || strings.HasPrefix(rel, "cluster/")
	}})
}

// onlySetAside is the one set-aside folder of dir, read.
func onlySetAside(t *testing.T, dir string) (SetAside, string) {
	t.Helper()
	list, names, err := ListSetAside(dir)
	if err != nil || len(list) != 1 || len(names) != 1 {
		t.Fatalf("ListSetAside = %+v %v %v, want one", list, names, err)
	}
	return list[0], names[0]
}

// sameRoot fails unless the copy holds root exactly as the live folder
// does: its type, its mode on unix, a file's content and mtime, a link's
// target, and for a folder everything below it. On Windows without the
// right to make a symlink a link's copy is a file holding its target
// (makeLinkAt).
func sameRoot(t *testing.T, live, copy, root string) {
	t.Helper()
	lp, cp := abs(live, root), abs(copy, root)
	lf, err := os.Lstat(lp)
	if err != nil {
		t.Fatal(err)
	}
	cf, err := os.Lstat(cp)
	if err != nil {
		t.Fatalf("%s is not set aside: %v", root, err)
	}
	if runtime.GOOS == "windows" && lf.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0 && cf.Mode().IsRegular() {
		lt, err := os.Readlink(lp)
		ct, _ := os.ReadFile(cp)
		if err != nil || string(ct) != lt {
			t.Fatalf("%s: the link's file holds %q, want %q (%v)", root, ct, lt, err)
		}
		return
	}
	if lf.Mode().Type() != cf.Mode().Type() || (runtime.GOOS != "windows" && lf.Mode().Perm() != cf.Mode().Perm()) {
		t.Fatalf("%s: mode %v != %v", root, cf.Mode(), lf.Mode())
	}
	switch {
	case lf.Mode()&(fs.ModeSymlink|fs.ModeIrregular) != 0:
		lt, err1 := os.Readlink(lp)
		ct, err2 := os.Readlink(cp)
		if err1 != nil || err2 != nil || lt != ct {
			t.Fatalf("%s: link %q (%v) != %q (%v)", root, ct, err2, lt, err1)
		}
	case lf.IsDir():
		if d := storetest.Diff(storetest.Take(t, lp, storetest.Options{}), storetest.Take(t, cp, storetest.Options{})); len(d) > 0 {
			t.Fatalf("%s differs:\n%s", root, strings.Join(d, "\n"))
		}
	default:
		lb, _ := os.ReadFile(lp)
		cb, _ := os.ReadFile(cp)
		if !bytes.Equal(lb, cb) || !lf.ModTime().Equal(cf.ModTime()) {
			t.Fatalf("%s: content or mtime differs", root)
		}
	}
}

// unitRoots are the roots of the unit name.
func unitRoots(t *testing.T, name string) []string {
	t.Helper()
	u, err := units.Parse(name)
	if err != nil {
		t.Fatal(err)
	}
	return u.Roots()
}

// What the old writer wrote after the cut is copied, unit by unit, and the
// epoch's segments go: site B, the account and B's index link
// (its own unit), with meta, files, modes, mtimes and the link as a link;
// site A, written only before the cut, is not.
func TestSetAsideCopiesUnitsWrittenAfterTheCut(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	a, _ := newSite(t, st, "<p>a</p>")
	b, _ := newSite(t, st, "<p>b</p>")
	if err := st.SaveFile(b, "docs/page.html", strings.NewReader("<p>page</p>")); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-48 * time.Hour).Truncate(time.Second)
	if err := os.Chtimes(filepath.Join(b.FilesDir(), "docs", "page.html"), old, old); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(filepath.Join(b.FilesDir(), "docs"), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(filepath.Join(b.FilesDir(), "docs", "page.html"), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	acct := abs(dir, "accounts/acc-1")
	if err := os.MkdirAll(acct, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(acct, "account.json"), []byte(`{"id":"acc-1"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	index := store.IndexUnit("edit-index/" + b.EditID)
	now := time.Now()
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	writeSegment(t, dir, 3, 40, recs(at, 40, store.SiteUnit(a.ViewID), 43, store.SiteUnit(b.ViewID),
		44, units.AccountName("acc-1"), 45, index))
	before := liveExceptCluster(t, dir)

	sums, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil)
	if err != nil {
		t.Fatal(err)
	}
	sa, name := onlySetAside(t, dir)
	want := []string{units.AccountName("acc-1"), index, store.SiteUnit(b.ViewID)}
	if !slices.Equal(sa.Units, want) || !slices.Equal(sa.Why, []string{"journal"}) || sa.Epoch != 3 || sa.AfterSeq != 42 ||
		sa.Node != "node-w-id" || !sa.At.Equal(now) {
		t.Fatalf("set-aside.json = %+v, want units %v, why [journal], epoch 3 after 42", sa, want)
	}
	if want := fmt.Sprintf("3-%s", now.UTC().Format("20060102T150405Z")); name != want {
		t.Errorf("the folder is %s, want %s", name, want)
	}
	if len(sums) != 1 || sums[0].Dir != name || sums[0].Units != 3 || sums[0].Epoch != 3 || sums[0].AfterSeq != 42 ||
		!slices.Equal(sums[0].Why, []string{"journal"}) {
		t.Errorf("summaries %+v", sums)
	}
	copyDir := abs(dir, DivergedDir+"/"+name+"/units")
	for _, u := range want {
		for _, root := range unitRoots(t, u) {
			sameRoot(t, dir, copyDir, root)
		}
	}
	if _, err := os.Lstat(abs(copyDir, "sites/"+a.ViewID)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("site A, written before the cut only, is set aside: %v", err)
	}
	// An instance restore carries the cluster folder, and takes only
	// files, folders and symlinks.
	if err := filepath.WalkDir(abs(dir, DivergedDir), func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if m := e.Type(); m&^(fs.ModeDir|fs.ModeSymlink) != 0 {
			t.Errorf("%s is a %v: an instance restore refuses it", p, m)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ep, err := journal.Epochs(abs(dir, units.JournalDir)); err != nil || len(ep) != 0 {
		t.Errorf("the journal holds epochs %v (%v) after the set-aside", ep, err)
	}
	if d := storetest.Diff(before, liveExceptCluster(t, dir)); len(d) > 0 {
		t.Fatalf("the set-aside changed the live tree:\n%s", strings.Join(d, "\n"))
	}
}

// The summaries a node reports of the set-asides it lists carry each
// record's reasons.
func TestAsideSummariesCarryWhy(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	list := []SetAside{
		{Epoch: 3, AfterSeq: 42, Units: []string{"site/a", "site/b"}, Why: []string{"journal", "git"}, At: at},
		{Epoch: 4, AfterSeq: 7, Units: []string{}, At: at},
	}
	got := asideSummaries(list, []string{"3-a", "4-b"})
	if len(got) != 2 || got[0].Dir != "3-a" || got[0].Units != 2 || !slices.Equal(got[0].Why, []string{"journal", "git"}) ||
		got[1].Dir != "4-b" || got[1].Why != nil {
		t.Fatalf("summaries %+v", got)
	}
}

// Container sites and the CLI's undrained notes are set aside as well:
// what an app or a command wrote is in no record. The notes go.
func TestSetAsideIncludesContainerSitesAndInboxNotes(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	app, _ := newSite(t, st, "<p>app</p>")
	off, _ := newSite(t, st, "<p>off</p>")
	noted, _ := newSite(t, st, "<p>noted</p>")
	for _, c := range []struct {
		s  *store.Site
		on bool
	}{{app, true}, {off, false}} {
		if err := st.Update(c.s, func(m *store.Meta) error {
			m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{Enabled: c.on}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := repl.WriteInbox(dir, []repl.InboxUnit{{Unit: store.SiteUnit(noted.ViewID)}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	writeSegment(t, dir, 3, 41, recs(at, 41, store.SiteUnit(off.ViewID), 42, store.SiteUnit(off.ViewID)))
	if _, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	sa, _ := onlySetAside(t, dir)
	want := []string{store.SiteUnit(app.ViewID), store.SiteUnit(noted.ViewID)}
	slices.Sort(want)
	if !slices.Equal(sa.Units, want) || !slices.Equal(sa.Why, []string{"containers", "inbox"}) {
		t.Fatalf("set-aside.json = %+v, want units %v, why [containers inbox]", sa, want)
	}
	if ents, err := os.ReadDir(abs(dir, units.InboxDir)); err != nil || len(ents) != 0 {
		t.Fatalf("the inbox after the set-aside: %v %v", ents, err)
	}
}

// The container sites are set aside only for an epoch no switchover ended.
// A switchover paused every project before the freeze, and the new writer
// caught up on the whole tree, the projects' data folders included, so
// the old writer's container sites hold nothing it lacks. After a
// promotion or a restore the new writer may have started on a copy taken
// while an app still wrote, and they are set aside.
func TestSetAsideContainerSitesUnlessASwitchoverEndedTheEpoch(t *testing.T) {
	t.Parallel()
	restored := State{Epoch: 4, History: []EpochEntry{{Epoch: 4, Kind: KindRestore, At: time.Now()}}}
	for _, c := range []struct {
		name  string
		st    State
		aside bool // the container site is set aside
	}{
		{"switchover", switchedFrom(4, 3, 42), false},
		{"promotion", takenFrom(4, 3, 42), true},
		{"restore", restored, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, st := asideStore(t)
			app, _ := newSite(t, st, "<p>app</p>")
			plain, _ := newSite(t, st, "<p>plain</p>")
			if err := st.Update(app, func(m *store.Meta) error {
				m.Mode, m.Container = store.ModeContainer, &store.ContainerMeta{Enabled: true}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
			var seqUnits []any
			for s := 1; s <= 42; s++ {
				seqUnits = append(seqUnits, s, store.SiteUnit(plain.ViewID))
			}
			writeSegment(t, dir, 3, 1, recs(at, seqUnits...))
			sums, err := setAside(dir, c.st, "node-w-id", now, quietLogger(), nil)
			if err != nil {
				t.Fatal(err)
			}
			if !c.aside {
				if len(sums) != 0 {
					t.Fatalf("setAside = %+v, want nothing set aside", sums)
				}
				if ok, _ := fileExists(abs(dir, DivergedDir)); ok {
					t.Fatal("something was set aside after a switchover")
				}
				return
			}
			sa, _ := onlySetAside(t, dir)
			if !slices.Contains(sa.Units, store.SiteUnit(app.ViewID)) || !slices.Contains(sa.Why, whyContainers) {
				t.Fatalf("set-aside.json = %+v, want the container site with why containers", sa)
			}
		})
	}
}

// Without an older epoch nothing is set aside, whatever the folder holds:
// a node that never was a writer neither drains an inbox nor runs apps.
func TestSetAsideNothingWithoutAnOlderEpoch(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	noted, _ := newSite(t, st, "<p>noted</p>")
	if err := repl.WriteInbox(dir, []repl.InboxUnit{{Unit: store.SiteUnit(noted.ViewID)}}); err != nil {
		t.Fatal(err)
	}
	if sums, err := setAside(dir, takenFrom(4, 3, 42), "node-f-id", time.Now(), quietLogger(), nil); err != nil || len(sums) != 0 {
		t.Fatalf("setAside = %v, %v", sums, err)
	}
	if ok, _ := fileExists(abs(dir, DivergedDir)); ok {
		t.Fatal("something was set aside")
	}
	if ents, err := os.ReadDir(abs(dir, units.InboxDir)); err != nil || len(ents) != 1 {
		t.Fatalf("the inbox: %v %v, want the note kept", ents, err)
	}
}

// Retained records that start past the cut hide what was written between:
// every unit of the tree is set aside.
func TestSetAsideWholeTreeWhenRecordsAreMissing(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	a, _ := newSite(t, st, "<p>a</p>")
	newSite(t, st, "<p>b</p>")
	now := time.Now()
	salt := "analytics/salts/" + now.UTC().Format("2006-01-02")
	putBelow(t, dir, salt, strings.Repeat("s", 32))
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	writeSegment(t, dir, 3, 60, recs(at, 60, store.SiteUnit(a.ViewID), 61, store.SiteUnit(a.ViewID), 62, store.SiteUnit(a.ViewID)))
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	walk, err := units.Walk(r, now, quietLogger())
	r.Close()
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	if _, ok := walk.Units[store.UnitSalts]; !ok {
		t.Fatal("the tree holds no salts")
	}
	for n := range walk.Units {
		if n != store.UnitSalts {
			want = append(want, n)
		}
	}
	slices.Sort(want)
	if _, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	sa, name := onlySetAside(t, dir)
	if !slices.Equal(sa.Units, want) || !slices.Equal(sa.Why, []string{"whole tree"}) {
		t.Fatalf("set-aside.json = %+v, want every unit %v, why [whole tree]", sa, want)
	}
	for _, u := range want {
		for _, root := range unitRoots(t, u) {
			if _, err := os.Lstat(abs(dir, root)); err == nil {
				sameRoot(t, dir, abs(dir, DivergedDir+"/"+name+"/units"), root)
			}
		}
	}
	noSalts(t, dir)
}

// noSalts checks that no set-aside holds an analytics salt.
func noSalts(t *testing.T, dir string) {
	t.Helper()
	got, err := filepath.Glob(filepath.Join(dir, filepath.FromSlash(DivergedDir), "*", "units", "analytics", "salts"))
	if err != nil || len(got) != 0 {
		t.Errorf("set-asides hold salts: %v, %v", got, err)
	}
}

func putBelow(t *testing.T, dir, rel, body string) {
	t.Helper()
	p := abs(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

// A visitor id can be tied to a person while the day's salt is there, so no
// copy keeps one: none is set aside, and those of an earlier release go.
func TestSetAsideHoldsNoSalts(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	a, _ := newSite(t, st, "<p>a</p>")
	now := time.Now()
	putBelow(t, dir, "analytics/salts/"+now.UTC().Format("2006-01-02"), strings.Repeat("s", 32))
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	writeSegment(t, dir, 3, 40, recs(at, 40, store.SiteUnit(a.ViewID), 43, store.UnitSalts, 44, store.SiteUnit(a.ViewID)))
	if _, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	sa, name := onlySetAside(t, dir)
	if !slices.Equal(sa.Units, []string{store.SiteUnit(a.ViewID)}) {
		t.Errorf("set aside %v, want the site alone", sa.Units)
	}
	noSalts(t, dir)
	units := DivergedDir + "/" + name + "/units/"
	putBelow(t, dir, units+"analytics/salts/2026-12-01", "salt")
	putBelow(t, dir, units+"analytics/other", "kept")
	if err := pruneDiverged(dir, now, quietLogger()); err != nil {
		t.Fatal(err)
	}
	noSalts(t, dir)
	for _, rel := range []string{"analytics/other", "sites/" + a.ViewID + "/meta.json"} {
		if ok, _ := fileExists(abs(dir, units+rel)); !ok {
			t.Errorf("%s is gone from the set-aside", rel)
		}
	}
}

// Salts alone are nothing to set aside.
func TestSetAsideNothingForSaltsAlone(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	a, _ := newSite(t, st, "<p>a</p>")
	now := time.Now()
	putBelow(t, dir, "analytics/salts/"+now.UTC().Format("2006-01-02"), strings.Repeat("s", 32))
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	writeSegment(t, dir, 3, 40, recs(at, 40, store.SiteUnit(a.ViewID), 43, store.UnitSalts))
	sums, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil)
	if err != nil || len(sums) != 0 {
		t.Errorf("setAside = %+v, %v; want nothing", sums, err)
	}
}

// After a planned switch the cut is the old writer's last record: nothing
// to set aside, and the segments go.
func TestSetAsideNothingAfterAPlannedSwitch(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	a, _ := newSite(t, st, "<p>a</p>")
	now := time.Now()
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	var seqUnits []any
	for s := 1; s <= 42; s++ {
		seqUnits = append(seqUnits, s, store.SiteUnit(a.ViewID))
	}
	writeSegment(t, dir, 3, 1, recs(at, seqUnits...))
	sums, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil)
	if err != nil || len(sums) != 0 {
		t.Fatalf("setAside = %v, %v", sums, err)
	}
	if ok, _ := fileExists(abs(dir, DivergedDir)); ok {
		t.Fatal("something was set aside after a planned switch")
	}
	if ep, err := journal.Epochs(abs(dir, units.JournalDir)); err != nil || len(ep) != 0 {
		t.Fatalf("the journal holds epochs %v (%v)", ep, err)
	}
}

// A repository a push wrote after the cut without a record (one the freeze
// cut, whose mark came too late) is set aside (git); one untouched since
// is not.
func TestSetAsideIncludesGitWrittenAfterTheCut(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	pushed, _ := newSite(t, st, "<p>pushed</p>")
	quiet, _ := newSite(t, st, "<p>quiet</p>")
	now := time.Now()
	cutAt := now.Add(-10 * time.Minute)
	old := cutAt.Add(-time.Hour)
	for _, s := range []*store.Site{pushed, quiet} {
		g := s.GitDir()
		if err := os.MkdirAll(filepath.Join(g, "refs", "heads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(g, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(g, "refs", "heads", "main"), []byte("0123\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, p := range []string{filepath.Join(g, "refs", "heads", "main"), filepath.Join(g, "HEAD"),
			filepath.Join(g, "refs", "heads"), filepath.Join(g, "refs"), g} {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	later := cutAt.Add(5 * time.Second)
	if err := os.Chtimes(filepath.Join(pushed.GitDir(), "refs", "heads", "main"), later, later); err != nil {
		t.Fatal(err)
	}
	writeSegment(t, dir, 3, 41, []journal.Record{
		{Seq: 41, Unit: store.SiteUnit(quiet.ViewID), Time: cutAt.Add(-time.Second).UnixMilli()},
		{Seq: 42, Unit: store.SiteUnit(quiet.ViewID), Time: cutAt.UnixMilli()},
	})
	if _, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	sa, name := onlySetAside(t, dir)
	if want := []string{store.SiteGitUnit(pushed.ViewID)}; !slices.Equal(sa.Units, want) || !slices.Equal(sa.Why, []string{"git"}) {
		t.Fatalf("set-aside.json = %+v, want %v, why [git]", sa, want)
	}
	sameRoot(t, dir, abs(dir, DivergedDir+"/"+name+"/units"), "sites/"+pushed.ViewID+"/git")
}

// Small files, meta.json and stats.json are copies; a large file is a hard
// link, and a copy where the link is refused.
func TestSetAsideCopiesSmallAndMetaFiles(t *testing.T) {
	dir, st := asideStore(t)
	s, _ := newSite(t, st, "<p>s</p>")
	if err := st.SaveFile(s, "small.bin", bytes.NewReader(bytes.Repeat([]byte{1}, 1<<10))); err != nil {
		t.Fatal(err)
	}
	if err := st.SaveFile(s, "large.bin", bytes.NewReader(bytes.Repeat([]byte{2}, 1<<20))); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	same := func(name, rel string) bool {
		t.Helper()
		a, err1 := os.Stat(abs(dir, rel))
		b, err2 := os.Stat(abs(dir, DivergedDir+"/"+name+"/units/"+rel))
		if err1 != nil || err2 != nil {
			t.Fatalf("%s: %v %v", rel, err1, err2)
		}
		return os.SameFile(a, b)
	}
	files := "sites/" + s.ViewID
	writeSegment(t, dir, 3, 43, recs(at, 43, store.SiteUnit(s.ViewID)))
	if _, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	_, name := onlySetAside(t, dir)
	if same(name, files+"/meta.json") || same(name, files+"/files/small.bin") {
		t.Error("meta.json or a 1 KiB file is a link to the live file")
	}
	if !same(name, files+"/files/large.bin") {
		t.Error("a 1 MiB file is not a hard link")
	}

	// A refused link is a copy, equal.
	defer func(prev func(*os.Root, string, string) error) { linkFile = prev }(linkFile)
	linkFile = func(*os.Root, string, string) error { return errors.New("refused") }
	writeSegment(t, dir, 4, 43, recs(at, 43, store.SiteUnit(s.ViewID)))
	later := now.Add(time.Minute)
	if _, err := setAside(dir, takenFrom(5, 4, 42), "node-w-id", later, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	name2 := fmt.Sprintf("4-%s", later.UTC().Format("20060102T150405Z"))
	if same(name2, files+"/files/large.bin") {
		t.Fatal("the refused link is a link")
	}
	live, _ := os.ReadFile(abs(dir, files+"/files/large.bin"))
	cp, _ := os.ReadFile(abs(dir, DivergedDir+"/"+name2+"/units/"+files+"/files/large.bin"))
	if !bytes.Equal(live, cp) {
		t.Fatal("the copy differs")
	}
}

// A set-aside that fails stops Boot, and keeps the segments and the notes
// (nothing is overwritten that was not set aside).
func TestSetAsideFailureStopsBoot(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a non-root unix user")
	}
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	setEpoch(t, ms, 3)
	f := ms[1]
	rewriteState(t, f.dir, func(s *State) {
		s.Epoch, s.Revision = 4, 1
		s.History = append(s.History, EpochEntry{Epoch: 4, Writer: ms[0].id.NodeID, Kind: KindPromote, FromEpoch: 3, FromSeq: 42, At: time.Now()})
	})
	fst, err := store.New(f.dir, "sitebin.example", 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := newSite(t, fst, "<p>s</p>")
	now := time.Now()
	at := func(seq uint64) time.Time { return now.Add(-time.Hour + time.Duration(seq)*time.Second) }
	writeSegment(t, f.dir, 3, 40, recs(at, 40, store.SiteUnit(s.ViewID), 43, store.SiteUnit(s.ViewID)))
	if err := repl.WriteInbox(f.dir, []repl.InboxUnit{{Unit: store.SiteUnit(s.ViewID)}}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(abs(f.dir, DivergedDir), 0o500); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(abs(f.dir, DivergedDir), 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(abs(f.dir, DivergedDir), 0o700) })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	n, err := Boot(ctx, f.dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": f.addr}), Options{Logger: quietLogger()})
	if n != nil {
		cancel()
		<-n.Done()
		t.Fatal("Boot started a node over a failed set-aside")
	}
	if err == nil || !strings.HasPrefix(err.Error(), "cluster: what this node wrote as the writer could not be set aside: ") ||
		!strings.HasSuffix(err.Error(), "; it does not start, so that nothing is overwritten") {
		t.Fatalf("Boot = %v", err)
	}
	if ep, err := journal.Epochs(abs(f.dir, units.JournalDir)); err != nil || !slices.Equal(ep, []uint64{3}) {
		t.Fatalf("the journal holds %v (%v), want epoch 3 kept", ep, err)
	}
	if ents, err := os.ReadDir(abs(f.dir, units.InboxDir)); err != nil || len(ents) != 1 {
		t.Fatalf("the inbox: %v %v, want the note kept", ents, err)
	}
	if ok, _ := fileExists(abs(f.dir, units.AppliedFile)); ok {
		t.Fatal("replication started")
	}
}

// A follower that holds an older epoch's segments was a writer; one
// that holds none was not.
func TestFormerWriter(t *testing.T) {
	t.Parallel()
	for _, held := range []bool{true, false} {
		t.Run(fmt.Sprint(held), func(t *testing.T) {
			t.Parallel()
			ms := clusterOf(t, "node-w", "node-f")
			setEpoch(t, ms, 3)
			if held {
				writeSegment(t, ms[1].dir, 2, 1, nil)
			}
			// Nothing to copy: the hook before a set-aside does not run.
			f := bootNode(t, ms[1].dir, ms[1].addr, Options{BeforeSetAside: func(context.Context) error {
				t.Error("BeforeSetAside ran with nothing to set aside")
				return nil
			}})
			if !f.node.Follower() {
				t.Fatal("F did not start as a follower")
			}
			if got := f.node.FormerWriter(); got != held {
				t.Fatalf("FormerWriter = %v, want %v", got, held)
			}
			if ep, err := journal.Epochs(abs(ms[1].dir, units.JournalDir)); err != nil || len(ep) != 0 {
				t.Fatalf("the journal holds %v (%v)", ep, err)
			}
		})
	}
}

// writeAsideRecord makes a set-aside folder name holding a set-aside.json at at.
func writeAsideRecord(t *testing.T, dir, name string, at time.Time) {
	t.Helper()
	writeAsideRecordOf(t, dir, name, SetAside{Epoch: 3, AfterSeq: 42, Units: []string{"license"}, Why: []string{"journal"}, At: at, Node: "x"})
}

// writeAsideRecordOf makes a set-aside folder name holding sa as its record.
func writeAsideRecordOf(t *testing.T, dir, name string, sa SetAside) {
	t.Helper()
	p := abs(dir, DivergedDir+"/"+name)
	if err := os.MkdirAll(filepath.Join(p, "units", "sites"), 0o700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(sa)
	if err := os.WriteFile(filepath.Join(p, "set-aside.json"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// asideAt is a set-aside folder name of epoch e at at.
func asideAt(e int, at time.Time) string {
	return fmt.Sprintf("%d-%s", e, at.UTC().Format("20060102T150405Z"))
}

// The prune removes a set-aside past divergedKeep by its record's time, or
// by its name's where the record cannot be read, and keeps a younger one
// and every folder whose name is no set-aside's, which ListSetAside skips.
func TestDivergedPrunedAfter30Days(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	old, young := now.Add(-31*24*time.Hour), now.Add(-29*24*time.Hour)
	oldName, youngName := asideAt(3, old), asideAt(4, young)
	writeAsideRecord(t, dir, oldName, old)
	writeAsideRecord(t, dir, youngName, young)
	// A record that says young in a folder whose name says old: the record wins.
	recYoung := asideAt(5, old)
	writeAsideRecord(t, dir, recYoung, young)
	// No record (a set-aside a crash cut short), and a record that does not
	// parse: the name's time decides.
	unreadOld, unreadYoung, brokenOld := asideAt(2, now.Add(-60*24*time.Hour)), asideAt(6, young), asideAt(7, old)
	for _, n := range []string{unreadOld, unreadYoung, brokenOld} {
		if err := os.MkdirAll(abs(dir, DivergedDir+"/"+n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(abs(dir, DivergedDir+"/"+brokenOld+"/set-aside.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Names that are no set-aside's are never removed.
	for _, n := range []string{"notes", "3-garbage", "x-" + old.UTC().Format("20060102T150405Z")} {
		if err := os.MkdirAll(abs(dir, DivergedDir+"/"+n), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	var logs syncBuf
	log := slog.New(slog.NewTextHandler(&logs, nil))
	if err := pruneDiverged(dir, now, log); err != nil {
		t.Fatal(err)
	}
	for name, kept := range map[string]bool{oldName: false, youngName: true, recYoung: true, unreadOld: false, unreadYoung: true,
		brokenOld: false, "notes": true, "3-garbage": true, "x-" + old.UTC().Format("20060102T150405Z"): true} {
		if ok, _ := fileExists(abs(dir, DivergedDir+"/"+name)); ok != kept {
			t.Errorf("%s kept %v, want %v", name, ok, kept)
		}
	}
	if err := pruneDiverged(dir, now, log); err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(logs.String(), "3-garbage"); n != 1 {
		t.Errorf("the folder of another name is warned about %d times, want once:\n%s", n, logs.String())
	}
	list, names, err := ListSetAside(dir)
	if err != nil || !slices.Equal(names, []string{youngName, recYoung}) || len(list) != 2 {
		t.Fatalf("ListSetAside = %+v %v %v, want %s and %s", list, names, err, youngName, recYoung)
	}
}

// A whole tree's record lists every unit, and is far larger than a MiB: it
// is listed, and pruned by its own time.
func TestLargeSetAsideRecordListsAndPrunes(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	now := time.Now()
	old, young := now.Add(-31*24*time.Hour), now.Add(-29*24*time.Hour)
	many := make([]string, 0, 40000)
	for i := range 40000 {
		many = append(many, fmt.Sprintf("site/%026d", i))
	}
	// The folders are named by a time that does not say old: only the
	// records' At can.
	oldName, youngName := asideAt(3, now), asideAt(4, now)
	writeAsideRecordOf(t, dir, oldName, SetAside{Epoch: 3, AfterSeq: 42, Units: many, Why: []string{whyWhole}, At: old, Node: "x"})
	writeAsideRecordOf(t, dir, youngName, SetAside{Epoch: 4, AfterSeq: 42, Units: many, Why: []string{whyWhole}, At: young, Node: "x"})
	if fi, err := os.Stat(abs(dir, DivergedDir+"/"+youngName+"/"+asideFile)); err != nil || fi.Size() <= 1<<20 {
		t.Fatalf("the record is %v bytes (%v), want more than a MiB", fi.Size(), err)
	}
	list, names, err := listSetAside(dir, quietLogger())
	if err != nil || len(list) != 2 || len(list[0].Units) != len(many) {
		t.Fatalf("listSetAside = %d %v %v, want both with every unit", len(list), names, err)
	}
	if err := pruneDiverged(dir, now, quietLogger()); err != nil {
		t.Fatal(err)
	}
	if _, names, err := listSetAside(dir, quietLogger()); err != nil || !slices.Equal(names, []string{youngName}) {
		t.Fatalf("after the prune: %v %v, want only %s", names, err, youngName)
	}
}

// writeAside writes the record compact: one line, no indent.
func TestSetAsideRecordIsCompact(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	a, _ := newSite(t, st, "<p>a</p>")
	now := time.Now()
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	writeSegment(t, dir, 3, 41, recs(at, 41, store.SiteUnit(a.ViewID), 43, store.SiteUnit(a.ViewID)))
	if _, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); err != nil {
		t.Fatal(err)
	}
	_, name := onlySetAside(t, dir)
	b, err := os.ReadFile(abs(dir, DivergedDir+"/"+name+"/"+asideFile))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(b, []byte("\n  ")) || bytes.Count(b, []byte("\n")) > 1 {
		t.Fatalf("the record is not compact:\n%s", b)
	}
}

// The hook before the set-aside runs once, before anything is copied or
// removed, and only when something is copied.
func TestSetAsideHookRunsBeforeTheCopy(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	a, _ := newSite(t, st, "<p>a</p>")
	if err := repl.WriteInbox(dir, []repl.InboxUnit{{Unit: store.SiteUnit(a.ViewID)}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	writeSegment(t, dir, 2, 1, recs(at, 1, store.SiteUnit(a.ViewID), 2, store.SiteUnit(a.ViewID)))
	writeSegment(t, dir, 3, 41, recs(at, 41, store.SiteUnit(a.ViewID), 43, store.SiteUnit(a.ViewID)))
	state := takenFrom(4, 3, 42)
	state.History = append([]EpochEntry{{Epoch: 3, Kind: KindPromote, FromEpoch: 2, FromSeq: 2, At: now}}, state.History...)
	calls := 0
	before := func() error {
		calls++
		if ok, _ := fileExists(abs(dir, DivergedDir)); ok {
			t.Error("something was set aside before the hook")
		}
		if ep, err := journal.Epochs(abs(dir, units.JournalDir)); err != nil || !slices.Equal(ep, []uint64{2, 3}) {
			t.Errorf("the journal holds %v (%v) at the hook, want both epochs", ep, err)
		}
		if ents, err := os.ReadDir(abs(dir, units.InboxDir)); err != nil || len(ents) != 1 {
			t.Errorf("the inbox at the hook: %v %v, want the note", ents, err)
		}
		return nil
	}
	sums, err := setAside(dir, state, "node-w-id", now, quietLogger(), before)
	if err != nil || len(sums) != 1 {
		t.Fatalf("setAside = %+v, %v, want one set-aside", sums, err)
	}
	if calls != 1 {
		t.Fatalf("the hook ran %d times, want once", calls)
	}
	// Nothing to copy: no hook.
	dir2, st2 := asideStore(t)
	b, _ := newSite(t, st2, "<p>b</p>")
	writeSegment(t, dir2, 3, 41, recs(at, 41, store.SiteUnit(b.ViewID), 42, store.SiteUnit(b.ViewID)))
	if _, err := setAside(dir2, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), func() error {
		t.Error("the hook ran with nothing to copy")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if ep, err := journal.Epochs(abs(dir2, units.JournalDir)); err != nil || len(ep) != 0 {
		t.Fatalf("the journal holds %v (%v), want the segments gone", ep, err)
	}
}

// A hook that fails stops the set-aside with nothing copied and nothing
// removed, and Boot with the set-aside's text.
func TestSetAsideHookErrorKeepsEverything(t *testing.T) {
	t.Parallel()
	ms := clusterOf(t, "node-w", "node-f")
	setEpoch(t, ms, 3)
	f := ms[1]
	rewriteState(t, f.dir, func(s *State) {
		s.Epoch, s.Revision = 4, 1
		s.History = append(s.History, EpochEntry{Epoch: 4, Writer: ms[0].id.NodeID, Kind: KindPromote, FromEpoch: 3, FromSeq: 42, At: time.Now()})
	})
	fst, err := store.New(f.dir, "sitebin.example", 64<<20, 1000)
	if err != nil {
		t.Fatal(err)
	}
	s, _ := newSite(t, fst, "<p>s</p>")
	now := time.Now()
	at := func(seq uint64) time.Time { return now.Add(-time.Hour + time.Duration(seq)*time.Second) }
	writeSegment(t, f.dir, 3, 40, recs(at, 40, store.SiteUnit(s.ViewID), 43, store.SiteUnit(s.ViewID)))
	if err := repl.WriteInbox(f.dir, []repl.InboxUnit{{Unit: store.SiteUnit(s.ViewID)}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var hooked atomic.Int32
	n, err := Boot(ctx, f.dir, envOf(map[string]string{"SITEBIN_CLUSTER_LISTEN": f.addr}), Options{Logger: quietLogger(),
		BeforeSetAside: func(context.Context) error { hooked.Add(1); return errors.New("the engine does not answer") }})
	if n != nil {
		cancel()
		<-n.Done()
		t.Fatal("Boot started a node over a failed hook")
	}
	if err == nil || !strings.HasPrefix(err.Error(), "cluster: what this node wrote as the writer could not be set aside: ") ||
		!strings.Contains(err.Error(), "the engine does not answer") ||
		!strings.HasSuffix(err.Error(), "; it does not start, so that nothing is overwritten") {
		t.Fatalf("Boot = %v", err)
	}
	if hooked.Load() != 1 {
		t.Fatalf("the hook ran %d times, want once", hooked.Load())
	}
	if ok, _ := fileExists(abs(f.dir, DivergedDir)); ok {
		if ents, _ := os.ReadDir(abs(f.dir, DivergedDir)); len(ents) > 0 {
			t.Fatalf("something was set aside: %v", ents)
		}
	}
	if ep, err := journal.Epochs(abs(f.dir, units.JournalDir)); err != nil || !slices.Equal(ep, []uint64{3}) {
		t.Fatalf("the journal holds %v (%v), want epoch 3 kept", ep, err)
	}
	if ents, err := os.ReadDir(abs(f.dir, units.InboxDir)); err != nil || len(ents) != 1 {
		t.Fatalf("the inbox: %v %v, want the note kept", ents, err)
	}
}

// A start that finds this node's record of an epoch already (an earlier
// start was cut between the record and the removal) only removes that
// epoch's segments and the notes: no second set-aside. Another node's
// record of the same epoch does not count.
func TestSetAsideRecordedEpochOnlyRemoves(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	a, _ := newSite(t, st, "<p>a</p>")
	if err := repl.WriteInbox(dir, []repl.InboxUnit{{Unit: store.SiteUnit(a.ViewID)}}); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	writeSegment(t, dir, 3, 41, recs(at, 41, store.SiteUnit(a.ViewID), 43, store.SiteUnit(a.ViewID)))
	earlier := now.Add(-time.Minute).Truncate(time.Second)
	mine := asideAt(3, earlier)
	writeAsideRecordOf(t, dir, mine, SetAside{Epoch: 3, AfterSeq: 42, Units: []string{store.SiteUnit(a.ViewID)}, Why: []string{whyJournal}, At: earlier, Node: "node-w-id"})
	sums, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), func() error {
		t.Error("the hook ran for an epoch set aside before")
		return nil
	})
	if err != nil || len(sums) != 0 {
		t.Fatalf("setAside = %+v, %v, want nothing new", sums, err)
	}
	if _, names, err := ListSetAside(dir); err != nil || !slices.Equal(names, []string{mine}) {
		t.Fatalf("the set-asides %v (%v), want only %s", names, err, mine)
	}
	if ep, err := journal.Epochs(abs(dir, units.JournalDir)); err != nil || len(ep) != 0 {
		t.Fatalf("the journal holds %v (%v), want the segments gone", ep, err)
	}
	if ents, err := os.ReadDir(abs(dir, units.InboxDir)); err == nil && len(ents) != 0 {
		t.Fatalf("the inbox holds %v, want the notes gone", ents)
	}

	// Another node's record of epoch 3 is no record of this node's.
	dir2, st2 := asideStore(t)
	b, _ := newSite(t, st2, "<p>b</p>")
	writeSegment(t, dir2, 3, 41, recs(at, 41, store.SiteUnit(b.ViewID), 43, store.SiteUnit(b.ViewID)))
	writeAsideRecordOf(t, dir2, asideAt(3, earlier), SetAside{Epoch: 3, AfterSeq: 42, Units: []string{}, Why: []string{whyJournal}, At: earlier, Node: "node-x-id"})
	if sums, err := setAside(dir2, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); err != nil || len(sums) != 1 {
		t.Fatalf("setAside with another node's record = %+v, %v, want one set-aside", sums, err)
	}
}

// Records after the cut that cannot all be there set aside the whole tree:
// a seq gap after the cut, or a segment that is not the last torn after
// the cut. A gap or a tear before the cut does not.
func TestSetAsideWholeTreeOnAGapOrATearAfterTheCut(t *testing.T) {
	t.Parallel()
	now := time.Now()
	at := func(s uint64) time.Time { return now.Add(-time.Hour + time.Duration(s)*time.Second) }
	for _, c := range []struct {
		name  string
		whole bool
		write func(t *testing.T, dir, unit string)
	}{
		{"a gap after the cut", true, func(t *testing.T, dir, unit string) {
			writeSegment(t, dir, 3, 41, recs(at, 41, unit, 43, unit, 46, unit))
		}},
		{"a gap before the cut", false, func(t *testing.T, dir, unit string) {
			writeSegment(t, dir, 3, 30, recs(at, 30, unit, 35, unit, 42, unit, 43, unit))
		}},
		{"a tear after the cut", true, func(t *testing.T, dir, unit string) {
			writeSegment(t, dir, 3, 41, recs(at, 41, unit, 43, unit))
			tearSegment(t, dir, 3, 41)
			writeSegment(t, dir, 3, 44, recs(at, 44, unit))
		}},
		{"a tear before the cut", false, func(t *testing.T, dir, unit string) {
			writeSegment(t, dir, 3, 30, recs(at, 30, unit, 31, unit))
			tearSegment(t, dir, 3, 30)
			writeSegment(t, dir, 3, 32, recs(at, 32, unit, 43, unit))
		}},
		{"a tear in the last segment", false, func(t *testing.T, dir, unit string) {
			writeSegment(t, dir, 3, 41, recs(at, 41, unit, 43, unit))
			tearSegment(t, dir, 3, 41)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			dir, st := asideStore(t)
			a, _ := newSite(t, st, "<p>a</p>")
			newSite(t, st, "<p>b</p>")
			c.write(t, dir, store.SiteUnit(a.ViewID))
			if _, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); err != nil {
				t.Fatal(err)
			}
			sa, _ := onlySetAside(t, dir)
			whole := slices.Equal(sa.Why, []string{whyWhole})
			if whole != c.whole {
				t.Fatalf("set-aside.json = %+v, whole tree %v, want %v", sa, whole, c.whole)
			}
			if !c.whole && !slices.Equal(sa.Units, []string{store.SiteUnit(a.ViewID)}) {
				t.Fatalf("units %v, want only site A", sa.Units)
			}
		})
	}
}

// tearSegment appends a line that is no record to epoch's segment that
// begins at first.
func tearSegment(t *testing.T, dir string, epoch, first uint64) {
	t.Helper()
	p := filepath.Join(abs(dir, units.JournalDir), fmt.Sprintf("%020d-%020d.jsonl", epoch, first))
	f, err := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(`{"s":99,"u":"site/x`); err != nil {
		t.Fatal(err)
	}
}

// While the sites are missing nothing is set aside, and what names the units
// written after the cut stays for the start that finds them again.
func TestSetAsideWaitsForMissingSites(t *testing.T) {
	t.Parallel()
	dir, st := asideStore(t)
	s, _ := newSite(t, st, "<p>s</p>")
	now := time.Now()
	at := func(seq uint64) time.Time { return now.Add(-time.Hour + time.Duration(seq)*time.Second) }
	writeSegment(t, dir, 3, 40, recs(at, 40, store.SiteUnit(s.ViewID), 43, store.SiteUnit(s.ViewID)))
	for _, step := range []func() error{
		func() error { return os.Rename(abs(dir, "sites"), abs(dir, "sites-away")) },
		func() error { return os.Mkdir(abs(dir, "sites"), 0o755) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil); !errors.Is(err, store.ErrSitesLost) || len(got) != 0 {
		t.Fatalf("setAside = %v, %v; want ErrSitesLost", got, err)
	}
	if ep, err := journal.Epochs(abs(dir, units.JournalDir)); err != nil || !slices.Equal(ep, []uint64{3}) {
		t.Fatalf("the journal holds %v (%v), want epoch 3 kept", ep, err)
	}
	for _, step := range []func() error{
		func() error { return os.Remove(abs(dir, "sites")) },
		func() error { return os.Rename(abs(dir, "sites-away"), abs(dir, "sites")) },
	} {
		if err := step(); err != nil {
			t.Fatal(err)
		}
	}
	got, err := setAside(dir, takenFrom(4, 3, 42), "node-w-id", now, quietLogger(), nil)
	if err != nil || len(got) != 1 {
		t.Fatalf("with the sites back: setAside = %v, %v", got, err)
	}
	if _, err := os.Stat(abs(dir, DivergedDir+"/"+got[0].Dir+"/units/sites/"+s.ViewID+"/meta.json")); err != nil {
		t.Errorf("the site was not set aside: %v", err)
	}
}
