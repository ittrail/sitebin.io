//go:build ee

package cluster

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// copyPath is a database copy beside its record.
func copyPath(dir, site, name string) string {
	return filepath.Join(dir, "cluster", "node", "replicas", site, "db", name)
}

func forget(t *testing.T, dir, stdin string, args ...string) (string, error) {
	t.Helper()
	return cliRun{stdin: stdin, deps: CommandDeps{ComposeServices: containers.ComposeServices}}.run(t, dir, append([]string{"replica", "forget"}, args...)...)
}

func requireHeld(t *testing.T, dir, site string, want bool, when string) {
	t.Helper()
	held, err := heldFolders(dir, site, containers.ComposeServices)
	if err != nil || (len(held) > 0) != want {
		t.Errorf("%s: held %+v, %v; want held %v", when, held, err, want)
	}
}

// marked reports whether a note for the running node names the site, so that
// the other nodes ask for it at once.
func marked(t *testing.T, dir, site string) bool {
	t.Helper()
	ents, err := os.ReadDir(filepath.Join(dir, filepath.FromSlash(units.InboxDir)))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(units.InboxDir), e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(b), store.SiteUnit(site)) {
			return true
		}
	}
	return false
}

// noCopy is the record of a database of which this node had half a first copy
// when it became the writer, and one that a newer one had replaced.
func noCopy(since, oldSince time.Time) dbreplica.Record {
	return dbreplica.Record{Folder: "db", Service: "db", Data: "d-0123abcd",
		State: dbreplica.Seeding, Since: since, Old: "d-89abcdef", OldSince: oldSince}
}

// After the command the project starts with what its folder has, and the other
// nodes take that. Nothing that was a copy of the database is deleted for it.
// The command may be cut after each of its steps, and is then simply run again.
func TestForgetLetsAnEmptyDatabaseStart(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	since, oldSince := time.Now().Add(-time.Hour), time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)
	for name, c := range map[string]struct {
		prepare func(site string)
		copies  map[string]string // in a kept copy, by the hex of its name
	}{
		"without a record, the folder reserved": {func(site string) { putFile(t, inSite(dir, site, "db"), "") }, nil},
		"without a record, the folder missing":  {func(string) {}, nil},
		"with half a copy and an old one": {func(site string) {
			putFile(t, inSite(dir, site, "db"), "")
			putFile(t, copyPath(dir, site, "d-0123abcd/ibdata1"), "half")
			putFile(t, copyPath(dir, site, "d-89abcdef/ibdata1"), "old")
			saveRecord(t, dir, site, noCopy(since, oldSince))
		}, map[string]string{"0123abcd": "half", "89abcdef": "old"}},
		"without a record, a copy beside it": {func(site string) {
			putFile(t, copyPath(dir, site, "d-0123abcd/ibdata1"), "half")
		}, map[string]string{"0123abcd": "half"}},
		"its replica is gone": {func(site string) {
			saveRecord(t, dir, site, aReplica("db", since))
			if err := os.RemoveAll(copyPath(dir, site, "d-0123abcd")); err != nil {
				t.Fatal(err)
			}
		}, nil},
		"its files complete by its record": {func(site string) {
			saveRecord(t, dir, site, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None})
		}, nil},
		"nobody knows its databases": {func(site string) {
			rewriteSite(t, dir, site, emptied)
			if err := dbreplica.SaveChecked(dir, dbreplica.Checked{Epoch: 1, Open: map[string][]string{site: nil}}); err != nil {
				t.Fatal(err)
			}
		}, nil},
	} {
		for cut := range len(forgetSteps(dir, HeldSite{Folder: "db"}, time.Time{})) + 1 {
			site := mysqlSite(t, dir)
			c.prepare(site)
			held, err := heldFolders(dir, site, containers.ComposeServices)
			if err != nil || len(held) != 1 {
				t.Fatalf("%s: held %+v, %v", name, held, err)
			}
			steps := forgetSteps(dir, held[0], time.Now())
			for _, step := range steps[:min(cut, len(steps))] {
				if err := step(); err != nil {
					t.Fatalf("%s, cut after %d: %v", name, cut, err)
				}
			}
			out, err := forget(t, dir, "yes\n", site)
			if nothingLeft := errors.Is(err, errNotHeld); err != nil && !nothingLeft || nothingLeft && cut == 0 {
				t.Fatalf("%s, cut after %d: %v\n%s", name, cut, err, out)
			} else if !nothingLeft && !marked(t, dir, site) {
				t.Errorf("%s, cut after %d: the running node is not told", name, cut)
			}
			requireHeld(t, dir, site, false, name)
			if _, err := os.Lstat(inSite(dir, site, "db")); !os.IsNotExist(err) {
				t.Errorf("%s, cut after %d: something keeps the folder's place: %v", name, cut, err)
			}
			// One that says "the files are complete" holds nothing, and may be left.
			if r, ok, err := dbreplica.Load(dir, site, "db"); ok && !r.Files || err != nil {
				t.Errorf("%s, cut after %d: the record is there: %+v, %v", name, cut, r, err)
			}
			kept, err := dbreplica.ListKept(dir, site)
			got := map[string]string{}
			for _, k := range kept {
				b, _ := os.ReadFile(copyPath(dir, site, k.Name+"/ibdata1"))
				hex := k.Name[len(k.Name)-8:]
				got[hex] = string(b)
				if !k.Waits || k.Since.IsZero() || hex == "89abcdef" && !k.Since.Equal(oldSince) {
					t.Errorf("%s, cut after %d: %+v", name, cut, k)
				}
			}
			if err != nil || !maps.Equal(got, c.copies) {
				t.Errorf("%s, cut after %d: kept %v, %v; want %v", name, cut, got, err, c.copies)
			}
		}
	}
}

// The question says what the site starts with, what is kept, and that another
// node may have the data. Any other answer than yes changes nothing.
func TestForgetAsksFirst(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	site := mysqlSite(t, dir)
	putFile(t, inSite(dir, site, "db"), "")
	putFile(t, copyPath(dir, site, "d-0123abcd/ibdata1"), "half")
	saveRecord(t, dir, site, noCopy(time.Now(), time.Time{}))
	putFile(t, copyPath(dir, site, "kept-20260504-89abcdef/ibdata1"), strings.Repeat("x", 3000))
	putFile(t, copyPath(dir, site, "d-00c0ffee/ibdata1"), strings.Repeat("x", 5000)) // of which the record knows nothing

	before := filesBelow(t, dir)
	delete(before, CLILockFile)
	for _, answer := range []string{"", "\n", "no\n", site + "\n"} {
		out, err := forget(t, dir, answer, site)
		if err == nil || !strings.Contains(err.Error(), "nothing changed") {
			t.Fatalf("the answer %q: %v", answer, err)
		}
		for _, want := range []string{site + "/db: " + dbreplica.ReasonNoCopy.Text(), "new, empty database", "kept-20260504-89abcdef", "2.9 KB",
			"d-0123abcd, 4 B, last written 20", "d-00c0ffee, 4.9 KB, last written 20", "It may be complete, and is kept",
			"promote --accept-loss", "is then lost, on every site", "delete"} {
			if !strings.Contains(out, want) {
				t.Errorf("the question does not say %q:\n%s", want, out)
			}
		}
	}
	after := filesBelow(t, dir)
	delete(after, CLILockFile)
	if !maps.Equal(before, after) {
		t.Errorf("something changed: %v, before %v", slices.Sorted(maps.Keys(after)), slices.Sorted(maps.Keys(before)))
	}

	out, err := forget(t, dir, "yes\n", site)
	kept, lerr := dbreplica.ListKept(dir, site)
	if err != nil || lerr != nil || len(kept) != 3 {
		t.Fatalf("yes: %v; kept %+v, %v\n%s", err, kept, lerr, out)
	}
	_, done, _ := strings.Cut(out, "type yes to")
	for _, k := range kept {
		if named := strings.Contains(done, "kept: db/"+k.Name); named != (k.Name != "kept-20260504-89abcdef") {
			t.Errorf("%s is named afterwards: %v\n%s", k.Name, named, done)
		}
	}

	whole := mysqlSite(t, dir)
	putFile(t, inSite(dir, whole, "db", "ibdata1"), "whole or not")
	putFile(t, recordPath(dir, whole, "db"), "{")
	out, err = forget(t, dir, "yes\n", store.SiteUnit(whole)) // as the log and a refused switch write it
	if err != nil || !strings.Contains(out, "1 file") || strings.Contains(out, "new, empty database") {
		t.Errorf("a folder with files: %v\n%s", err, out)
	}
	if b, err := os.ReadFile(inSite(dir, whole, "db", "ibdata1")); string(b) != "whole or not" {
		t.Errorf("the site's own files changed: %q, %v", b, err)
	}
	requireHeld(t, dir, whole, false, "with files")

	// Which copies there are must be known before anybody decides.
	unlisted := mysqlSite(t, dir)
	putFile(t, copyPath(dir, unlisted, ""), "no folder")
	if out, err := forget(t, dir, "yes\n", unlisted); err == nil || !strings.Contains(err.Error(), "repair") || strings.Contains(out, "type yes") {
		t.Errorf("copies that cannot be listed: %v\n%s", err, out)
	}
	requireHeld(t, dir, unlisted, true, "with copies that cannot be listed")

	unknown := mysqlSite(t, dir, emptied)
	if out, err := forget(t, dir, "yes\n", unknown); !errors.Is(err, errNotHeld) {
		t.Errorf("on a node that had the site all along: %v\n%s", err, out)
	}
	if err := dbreplica.SaveChecked(dir, dbreplica.Checked{Epoch: 1, Open: map[string][]string{unknown: nil}}); err != nil {
		t.Fatal(err)
	}
	out, err = forget(t, dir, "no\n", unknown)
	if err == nil || !strings.Contains(out, dbreplica.ReasonUnknown.Text()+": "+store.ComposeFile+" is missing") || !strings.Contains(out, "Repair the file first") {
		t.Errorf("nobody knows its databases: %v\n%s", err, out)
	}
	requireHeld(t, dir, unknown, true, "nobody knows its databases")
}

// Nothing takes a replica over while containers are off. It is complete, so it is
// kept until a person decides, and the site is free.
func TestForgetKeepsAReplicaThatNothingTakesOver(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	site := mysqlSite(t, dir)
	saveRecord(t, dir, site, aReplica("db", time.Now()))
	putFile(t, copyPath(dir, site, "d-0123abcd/ibdata1"), "the whole database")
	putFile(t, filepath.Join(dir, filepath.FromSlash(PeersFile)), `{"containers_off":true}`)
	if out := statusText(t, dir); !strings.Contains(out, dbreplica.ReasonContainersOff.Text()) || !strings.Contains(out, "replica forget <site>") {
		t.Errorf("status:\n%s", out)
	}
	out, err := forget(t, dir, "no\n", site)
	if err == nil || !strings.Contains(out, dbreplica.ReasonContainersOff.Text()) || !strings.Contains(out, "d-0123abcd, 18 B, last written 20") || !strings.Contains(out, "It is complete, and is kept") {
		t.Errorf("no: %v\n%s", err, out)
	}
	requireHeld(t, dir, site, true, "after no")
	if out, err := forget(t, dir, "yes\n", site); err != nil || !strings.Contains(out, "kept: db/kept-") {
		t.Fatalf("yes: %v\n%s", err, out)
	}
	requireHeld(t, dir, site, false, "after yes")
	kept, err := dbreplica.ListKept(dir, site)
	if err != nil || len(kept) != 1 || !kept[0].Waits || kept[0].Why != dbreplica.ReasonContainersOff || time.Since(kept[0].Since) > time.Minute {
		t.Fatalf("kept %+v, %v", kept, err)
	}
	if b, err := os.ReadFile(copyPath(dir, site, kept[0].Name+"/ibdata1")); string(b) != "the whole database" {
		t.Errorf("the copy holds %q, %v", b, err)
	}
}

// Nothing takes a replica over for a site that has left container mode, so a
// person is told how the site gets out again.
func TestForgetOfASiteThatRunsNoContainersAnyMore(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	left := func(m *store.Meta) { m.Mode, m.Container.Enabled = store.ModeWebserver, false }
	for what, inFolder := range map[string]func(site string){
		"no folder":        func(string) {},
		"a page in it":     func(site string) { putFile(t, inSite(dir, site, "db", "index.html"), "a page") },
		"a reserved place": func(site string) { putFile(t, inSite(dir, site, "db"), "") },
	} {
		site := mysqlSite(t, dir, left)
		saveRecord(t, dir, site, aReplica("db", time.Now()))
		putFile(t, copyPath(dir, site, "d-0123abcd/ibdata1"), "the whole database")
		inFolder(site)
		why := dbreplica.ReasonNoContainerSite.Text()
		if out := statusText(t, dir); !strings.Contains(out, site+"/db: "+why) || !strings.Contains(out, "without containers: "+site+"/db. ") || !strings.Contains(out, "by itself") {
			t.Errorf("%s: status:\n%s", what, out)
		}
		out, err := forget(t, dir, "no\n", site)
		if err == nil || !strings.Contains(out, why) || !strings.Contains(out, "It is complete, and is kept") || !strings.Contains(out, "goes out as it is") {
			t.Errorf("%s: no: %v\n%s", what, err, out)
		}
		for _, wrong := range []string{"start", "another node", "answer no"} { // there is nothing to start, and no better copy
			if strings.Contains(out, wrong) {
				t.Errorf("%s: %q in\n%s", what, wrong, out)
			}
		}
		requireHeld(t, dir, site, true, what+": after no")
		if out, err := forget(t, dir, "yes\n", site); err != nil || !strings.Contains(out, "kept: db/kept-") || strings.Contains(out, "start") {
			t.Fatalf("%s: yes: %v\n%s", what, err, out)
		}
		requireHeld(t, dir, site, false, what+": after yes")
		kept, err := dbreplica.ListKept(dir, site)
		if err != nil || len(kept) != 1 || !kept[0].Waits || kept[0].Why != dbreplica.ReasonNoContainerSite {
			t.Fatalf("%s: kept %+v, %v", what, kept, err)
		}
		requireText(t, copyPath(dir, site, kept[0].Name+"/ibdata1"), "the whole database")
		if what == "a page in it" {
			requireText(t, inSite(dir, site, "db", "index.html"), "a page")
		} else if _, err := os.Lstat(inSite(dir, site, "db")); !os.IsNotExist(err) {
			t.Errorf("%s: the place is still taken: %v", what, err)
		}
	}
}

// What cannot be read has to be repaired. The command says what it is, and never
// promises that --force gets past it when it does not.
func TestForgetOfASiteThatCannotBeRead(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	node := func(kind, site string) string { return filepath.Join(dir, "cluster", "node", kind, site) }
	broken := func(site string) { putFile(t, filepath.Join(dir, "sites", site, "meta.json"), "{") }
	for what, c := range map[string]struct {
		prepare func(site string)
		names   string // the path the refusal names
	}{
		"the records":              {func(site string) { putFile(t, node("replicas", site), "no folder") }, "replicas/"},
		"whether it was started":   {func(site string) { putFile(t, node("databases", site), "no folder") }, "databases/"},
		"meta.json, and no record": {broken, "meta.json"},
		// Whether the replica is still to be taken over is not known either.
		"meta.json, and a replica": {func(site string) { broken(site); saveRecord(t, dir, site, aReplica("db", time.Now())) }, "meta.json"},
	} {
		if runtime.GOOS == "windows" && c.names == "databases/" {
			continue // a path below a file is "not there" on Windows, not an error
		}
		site := mysqlSite(t, dir)
		c.prepare(site)
		for _, args := range [][]string{{site}, {site, "--force"}} {
			out, err := forget(t, dir, "yes\n", args...)
			if err == nil || !strings.Contains(err.Error(), c.names) || !strings.Contains(err.Error(), "repair that on this node first") || strings.Contains(err.Error(), "--force") {
				t.Errorf("%s, %q: %v\n%s", what, args[1:], err, out)
			}
		}
	}

	// With a record this node knows what it lacks.
	site := mysqlSite(t, dir)
	b, err := os.ReadFile(filepath.Join(dir, "sites", site, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	saveRecord(t, dir, site, noCopy(time.Now(), time.Time{}))
	broken(site)
	if _, err := forget(t, dir, "yes\n", site); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("a record, and a broken meta.json: %v", err)
	}
	if out, err := forget(t, dir, "yes\n", site, "--force"); err != nil || !strings.Contains(out, "held back all the same until") {
		t.Errorf("with --force: %v\n%s", err, out)
	}
	if held, err := heldFolders(dir, site, nil); len(held) != 0 || err == nil {
		t.Errorf("held %+v, %v; want the error only", held, err)
	}
	putFile(t, filepath.Join(dir, "sites", site, "meta.json"), string(b))
	requireHeld(t, dir, site, false, "once meta.json is repaired")
}

// answers says yes, and does something before.
type answers struct{ before func() }

func (a answers) Read(p []byte) (int, error) { a.before(); return copy(p, "yes\n"), nil }

// A question can wait for hours. A site that was locked meanwhile is evidence.
func TestForgetLooksAtTheLockAgain(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	const name = "kept-20260504-0123abcd"
	site := mysqlSite(t, dir)
	putFile(t, copyPath(dir, site, name+"/ibdata1"), "x")
	unlocked := func(m *store.Meta) { m.Locked = nil }
	locks := answers{func() {
		rewriteSite(t, dir, site, func(m *store.Meta) {
			m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByAdmin, Hold: &store.LockHold{}}
		})
	}}
	for _, args := range [][]string{{site}, {site, name}} {
		rewriteSite(t, dir, site, unlocked)
		out, err := cliRun{in: locks}.run(t, dir, append([]string{"replica", "forget"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "evidence hold") || !strings.Contains(out, "type yes") {
			t.Errorf("%q: %v\n%s", args, err, out)
		}
	}
	requireHeld(t, dir, site, true, "locked meanwhile")
	if ok, err := fileExists(copyPath(dir, site, name+"/ibdata1")); !ok || err != nil {
		t.Errorf("the copy is there: %v, %v", ok, err)
	}
}

// Whoever said yes once need not be asked again, and must not be told that there
// is no such copy while it takes its room.
func TestForgetFinishesARemovalThatWasCut(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	const name = "kept-20260504-0123abcd"
	for what, prepare := range map[string]func(site string){
		"half removed": func(site string) {
			putFile(t, copyPath(dir, site, "gone-"+name+"/ibdata1"), "x")
			putFile(t, copyPath(dir, site, name+".json"), "{}")
		},
		"only its note is left": func(site string) { putFile(t, copyPath(dir, site, name+".json"), "{}") },
	} {
		for _, arg := range []string{name, "db/" + name} {
			site := mysqlSite(t, dir, func(m *store.Meta) { m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByAdmin} })
			prepare(site)
			if _, err := forget(t, dir, "", site, arg); err == nil || !strings.Contains(err.Error(), "--force") {
				t.Errorf("%s, %s, of a locked site: %v", what, arg, err)
			}
			if out, err := forget(t, dir, "", site, arg, "--force"); err != nil || !strings.Contains(out, "is deleted") {
				t.Errorf("%s, %s: %v\n%s", what, arg, err, out)
			}
			if left := filesBelow(t, copyPath(dir, site, "")); len(left) != 0 {
				t.Errorf("%s, %s: left %v", what, arg, left)
			}
			if _, err := forget(t, dir, "", site, arg, "--force"); err == nil || !strings.Contains(err.Error(), "no copy") {
				t.Errorf("%s, %s, once more: %v", what, arg, err)
			}
		}
	}
}

// A replica that waits to be taken over is a complete copy: then there is
// nothing to give up. On another node than the writer the command does nothing.
func TestForgetOnlyWithoutACopy(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	dir := f.dir["node-a"]
	refused := func(dir, site, want string) {
		t.Helper()
		before := filesBelow(t, filepath.Join(dir, "cluster", "node", "replicas"))
		out, err := forget(t, dir, "yes\n", site)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("forget = %v, want %q\n%s", err, want, out)
		}
		if after := filesBelow(t, filepath.Join(dir, "cluster", "node", "replicas")); !maps.Equal(before, after) {
			t.Errorf("%s: the replicas changed", want)
		}
		if started, err := dbreplica.Started(dir, site, "db"); started || err != nil {
			t.Errorf("%s: started %v, %v", want, started, err)
		}
	}
	taking := mysqlSite(t, dir)
	putFile(t, copyPath(dir, taking, "d-0123abcd/ibdata1"), "whole")
	saveRecord(t, dir, taking, aReplica("db", time.Now()))
	refused(dir, taking, "complete copy")
	requireHeld(t, dir, taking, true, "the replica that is taken over")

	ready := mysqlSite(t, dir)
	putFile(t, inSite(dir, ready, "db", "ibdata1"), "x")
	refused(dir, ready, "not held back")
	refused(dir, ids.New(), "no site")

	b := f.dir["node-b"]
	site := mysqlSite(t, b)
	saveRecord(t, b, site, noCopy(time.Now(), time.Time{}))
	refused(b, site, "node-a")

	alone := t.TempDir()
	if _, err := forget(t, alone, "yes\n", site); err == nil {
		t.Error("forget without a cluster")
	}
	for _, args := range [][]string{{}, {"replica"}, {"replica", "frob"}, {"replica", "forget"}, {"replica", "forget", "../x"}, {"replica", "forget", site, "x", "y"},
		{"replica", "forget", site, "kept-1"}, {"replica", "forget", site, "../kept-20260504-89abcdef"}, {"replica", "forget", "--frob", site}} {
		if _, err := (cliRun{}).run(t, dir, args...); !errors.Is(err, ext.ErrUsage) {
			t.Errorf("%v = %v, want a usage error", args, err)
		}
	}

	// Of two databases only the one without a copy is given up.
	two := mysqlSite(t, dir, func(m *store.Meta) {
		m.Container.Services = append(m.Container.Services, store.ContainerService{Name: "old", Image: "mysql-8.4", Volumes: []string{"olddb:/var/lib/mysql"}})
	})
	saveRecord(t, dir, two, aReplica("olddb", time.Now()))
	out, err := forget(t, dir, "yes\n", two)
	if err != nil || !strings.Contains(out, two+"/olddb") {
		t.Errorf("with a second database: %v\n%s", err, out)
	}
	if held, err := heldFolders(dir, two, containers.ComposeServices); err != nil || len(held) != 1 || held[0].Folder != "olddb" || held[0].Reason != dbreplica.ReasonTakingOver {
		t.Errorf("held %+v, %v; want the replica that is taken over", held, err)
	}
}

// What an unreadable record knew is lost, and which of the copies beside it was
// the good one. So all of them are kept until somebody decides.
func TestForgetOfAnUnreadableRecordKeepsItsData(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	site := mysqlSite(t, dir)
	putFile(t, inSite(dir, site, "db"), "")
	putFile(t, recordPath(dir, site, "db"), `{"use":"rep`)
	putFile(t, copyPath(dir, site, "d-0123abcd/ibdata1"), "one")
	putFile(t, copyPath(dir, site, "d-89abcdef/ibdata1"), "two")
	if out, err := forget(t, dir, "yes\n", site); err != nil || !strings.Contains(out, dbreplica.ReasonUnreadable.Text()) {
		t.Fatalf("%v\n%s", err, out)
	}
	requireHeld(t, dir, site, false, "afterwards")
	kept, err := dbreplica.ListKept(dir, site)
	if err != nil || len(kept) != 2 {
		t.Fatalf("kept %+v, %v", kept, err)
	}
	for i, want := range []string{"one", "two"} {
		k := kept[i]
		if b, err := os.ReadFile(copyPath(dir, site, k.Name+"/ibdata1")); string(b) != want || !k.Waits || k.Why != dbreplica.ReasonUnreadable || time.Since(k.Since) > time.Minute {
			t.Errorf("%+v holds %q, %v; want %q", k, b, err, want)
		}
	}
}

// On any node: a copy that is out of use goes when somebody says so.
func TestForgetACopy(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	for name, dir := range f.dir {
		site := ids.New() // which may be deleted already
		const copyName, other = "kept-20260504-0123abcd", "kept-20260504-89abcdef"
		putFile(t, copyPath(dir, site, "d-89abcdef/ibdata1"), "other")
		if err := dbreplica.Keep(dir, site, "db", "d-89abcdef", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: time.Date(2026, 5, 4, 0, 0, 0, 0, time.UTC)}); err != nil {
			t.Fatal(err)
		}
		putFile(t, copyPath(dir, site, "d-0123abcd/ibdata1"), strings.Repeat("x", 3000))
		if err := dbreplica.Keep(dir, site, "db", "d-0123abcd", dbreplica.Kept{Why: dbreplica.ReasonInterrupted, Waits: true, Since: time.Date(2026, 5, 4, 3, 2, 1, 0, time.UTC)}); err != nil {
			t.Fatal(err)
		}
		there := func(n string) bool {
			ok, err := fileExists(copyPath(dir, site, n+"/ibdata1"))
			if err != nil {
				t.Fatal(err)
			}
			return ok
		}

		out, err := forget(t, dir, "no\n", site, copyName)
		if err == nil || !there(copyName) {
			t.Errorf("%s: the answer no: %v, there %v", name, err, there(copyName))
		}
		for _, want := range []string{copyName, "2.9 KB", "2026-05-04T03:02:01Z", dbreplica.ReasonInterrupted.Text()} {
			if !strings.Contains(out, want) {
				t.Errorf("%s: the question does not say %q:\n%s", name, want, out)
			}
		}
		if _, err := forget(t, dir, "yes\n", site, "kept-20260504-ffffffff"); err == nil || !strings.Contains(err.Error(), copyName) || !strings.Contains(err.Error(), other) {
			t.Errorf("%s: a copy that is not there: %v; want the ones that are", name, err)
		}
		request := copyPath(dir, site, "use.json")
		putFile(t, request, "{}")
		if _, err := forget(t, dir, "yes\n", site, copyName, "--force"); err == nil || !there(copyName) {
			t.Errorf("%s: a copy somebody asked to use: %v, there %v", name, err, there(copyName))
		}
		if err := os.Remove(request); err != nil {
			t.Fatal(err)
		}
		if _, err := forget(t, dir, "yes\n", site, "db/"+copyName); err != nil || there(copyName) || !there(other) {
			t.Errorf("%s: %v; there %v, the other %v", name, err, there(copyName), there(other))
		}
		if kept, err := dbreplica.ListKept(dir, site); err != nil || len(kept) != 1 || kept[0].Name != other {
			t.Errorf("%s: kept %+v, %v", name, kept, err)
		}
	}
}

// A locked site is evidence, and so are the copies of its database: the one
// that is removed, and those the other nodes would drop.
func TestForgetOfALockedSitesCopyNeedsForce(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	const name = "kept-20260504-0123abcd"
	for what, change := range map[string]func(site string){
		"locked": func(site string) {
			rewriteSite(t, dir, site, func(m *store.Meta) { m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByAdmin} })
		},
		"a site that cannot be read": func(site string) { putFile(t, filepath.Join(dir, "sites", site, "meta.json"), "{") },
	} {
		site := mysqlSite(t, dir)
		putFile(t, copyPath(dir, site, name+"/ibdata1"), "x")
		change(site)
		if _, err := forget(t, dir, "yes\n", site, name); err == nil || !strings.Contains(err.Error(), "--force") {
			t.Errorf("%s: %v", what, err)
		}
		if ok, _ := fileExists(copyPath(dir, site, name+"/ibdata1")); !ok {
			t.Fatalf("%s: the copy is gone without --force", what)
		}
		if out, err := forget(t, dir, "yes\n", site, name, "--force"); err != nil {
			t.Errorf("%s: with --force: %v\n%s", what, err, out)
		}
		if ok, _ := fileExists(copyPath(dir, site, name+"/ibdata1")); ok {
			t.Errorf("%s: the copy is there after --force", what)
		}
	}
	site := mysqlSite(t, dir, func(m *store.Meta) { m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByAdmin} })
	if _, err := forget(t, dir, "yes\n", site); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("a locked site's database: %v", err)
	}
	requireHeld(t, dir, site, true, "without --force")
	if out, err := forget(t, dir, "yes\n", "--force", site); err != nil {
		t.Errorf("with --force: %v\n%s", err, out)
	}
	requireHeld(t, dir, site, false, "with --force")
}
