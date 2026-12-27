//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// mysqlSite writes a container site with a MySQL in its folder db into dir, as
// a writer's data folder has it after the project was started once, but without
// the folder db. change adjusts its state.
func mysqlSite(t *testing.T, dir string, change ...func(*store.Meta)) string {
	t.Helper()
	at := time.Now().Add(-24 * time.Hour).UTC()
	m := store.Meta{ID: ids.New(), Mode: store.ModeContainer, Container: &store.ContainerMeta{
		Enabled: true, Status: store.ContainerRunning, AppliedAt: &at,
		Services: []store.ContainerService{
			{Name: "app", Image: "alpine-node-22", Volumes: []string{"app:/app"}},
			{Name: "db", Image: "mysql-8.4", Volumes: []string{"conf:/etc/mysql/conf.d:ro", "db:/var/lib/mysql"}},
		},
	}}
	for _, fn := range change {
		fn(&m)
	}
	writeSite(t, dir, m)
	return m.ID
}

func writeSite(t *testing.T, dir string, m store.Meta) {
	t.Helper()
	b, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "sites", m.ID, "files"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sites", m.ID, "meta.json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// inSite is a path in a site's files.
func inSite(dir, site string, rel ...string) string {
	return filepath.Join(append([]string{dir, "sites", site, "files"}, rel...)...)
}

func putFile(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// aReplica is the record of a replica in use since since.
func aReplica(folder string, since time.Time) dbreplica.Record {
	return dbreplica.Record{Folder: folder, Service: "db", Data: "d-0123abcd", Use: dbreplica.UseReplica, Exclude: true,
		State: dbreplica.Replicating, Since: since}
}

// saveRecord saves r with the copy it names beside it, if it names one.
func saveRecord(t *testing.T, dir, site string, r dbreplica.Record) {
	t.Helper()
	if r.Data != "" {
		if err := os.MkdirAll(filepath.Join(filepath.Dir(recordPath(dir, site, r.Folder)), r.Data), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := dbreplica.Save(dir, site, r); err != nil {
		t.Fatal(err)
	}
}

func recordPath(dir, site, folder string) string {
	return filepath.Join(dir, "cluster", "node", "replicas", site, folder, "state.json")
}

// requireReady asks what a follower's request is answered by.
func requireReady(t *testing.T, w *testNode, site string, want bool, when string) {
	t.Helper()
	ready, err := w.node.siteReady(site)
	if ready != want || err != nil {
		t.Errorf("%s: ready %v, %v; want %v", when, ready, err, want)
	}
	if held := w.node.ReplWriter().HeldBack(site); held == want {
		t.Errorf("%s: held back %v", when, held)
	}
	if held := w.node.SiteHeld(site); held == want {
		t.Errorf("%s: SiteHeld = %v", when, held)
	}
}

// As long as a record says that a database is not in the site's files, nothing
// else counts: not what lies in the folder, and not whether the project runs.
func TestASiteIsHeldWhileARecordSaysSo(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	stopped := func(m *store.Meta) { m.Container.Enabled, m.Container.Status = false, store.ContainerStopped }
	locked := func(m *store.Meta) { m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByAdmin} }
	left := func(m *store.Meta) {
		m.Mode, m.Container.Enabled, m.Container.Services = store.ModeWebserver, false, nil
	}
	for what, change := range map[string]func(*store.Meta){"running": func(*store.Meta) {}, "stopped": stopped, "locked": locked, "out of container mode": left} {
		site := mysqlSite(t, w.dir, change)
		putFile(t, inSite(w.dir, site, "db", "ibdata1"), "half-way")
		requireReady(t, w, site, true, what+", with its database")
		saveRecord(t, w.dir, site, aReplica("db", time.Now()))
		requireReady(t, w, site, false, what+", with a record")
		if err := dbreplica.RemoveRecord(w.dir, site, "db"); err != nil {
			t.Fatal(err)
		}
		requireReady(t, w, site, true, what+", taken over")
	}
	// Of a site that was deleted nobody needs a copy, also while something of it
	// cannot be removed here.
	site := mysqlSite(t, w.dir)
	saveRecord(t, w.dir, site, aReplica("db", time.Now()))
	requireReady(t, w, site, false, "before it is deleted")
	writeSite(t, w.dir, store.Meta{ID: site, Mode: store.ModeContainer, Container: &store.ContainerMeta{},
		Locked: &store.SiteLock{At: time.Now(), By: store.LockByDelete}})
	requireReady(t, w, site, true, "deleted, with a record")
	// A record cannot make files complete that are not there: then this node never
	// had the database, and another one may.
	for what, change := range map[string]func(*store.Meta){"running": func(*store.Meta) {}, "stopped": stopped} {
		files := mysqlSite(t, w.dir, change)
		saveRecord(t, w.dir, files, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None})
		requireReady(t, w, files, false, what+", its files complete by its record, and none are there")
		putFile(t, inSite(w.dir, files, "db", "ibdata1"), "x")
		requireReady(t, w, files, true, what+", its files complete by its record")
	}
}

// Without a record the folder decides, where a database has run.
func TestASiteWithoutARecordIsHeldUntilItsFirstStart(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	for what, put := range map[string]func(site string){
		"no folder":         func(string) {},
		"an empty folder":   func(site string) { os.Mkdir(inSite(w.dir, site, "db"), 0o755) },
		"a reserved folder": func(site string) { putFile(t, inSite(w.dir, site, "db"), "") },
		"folders without a file": func(site string) {
			putFile(t, inSite(w.dir, site, "db", "undo_001"), "") // as good as none
			os.MkdirAll(inSite(w.dir, site, "db", "mysql", "deeper"), 0o755)
		},
		"no files at all":   func(site string) { os.Remove(inSite(w.dir, site)) },
		"a stopped project": func(site string) { rewriteSite(t, w.dir, site, func(m *store.Meta) { m.Container.Enabled = false }) },
		"a site that expired": func(site string) {
			past := time.Now().Add(-time.Hour)
			rewriteSite(t, w.dir, site, func(m *store.Meta) { m.ExpiresAt = &past })
		},
	} {
		site := mysqlSite(t, w.dir)
		put(site)
		requireReady(t, w, site, false, what)
		if err := dbreplica.SetStarted(w.dir, site, "db"); err != nil {
			t.Fatal(err)
		}
		requireReady(t, w, site, true, what+", started")
		if err := dbreplica.ClearStarted(w.dir); err != nil {
			t.Fatal(err)
		}
		requireReady(t, w, site, false, what+", on a new writer")
		os.RemoveAll(inSite(w.dir, site, "db"))
		putFile(t, inSite(w.dir, site, "db", "mysql", "ibdata1"), "x")
		requireReady(t, w, site, true, what+", with a database now")
	}

	other := mysqlSite(t, w.dir)
	putFile(t, inSite(w.dir, other, "db"), "a file somebody uploaded")
	requireReady(t, w, other, true, "something else in its place")
}

func rewriteSite(t *testing.T, dir, site string, change func(*store.Meta)) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, "sites", site, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.DecodeMeta(b)
	if err != nil {
		t.Fatal(err)
	}
	change(&m)
	writeSite(t, dir, m)
}

// Only the folder of the database itself counts.
func TestAnEmptyFolderForSettingsHoldsNothing(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	site := mysqlSite(t, w.dir)
	putFile(t, inSite(w.dir, site, "db", "ibdata1"), "x")
	for _, folder := range []string{"conf", "app"} {
		if err := os.Mkdir(inSite(w.dir, site, folder), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	requireReady(t, w, site, true, "empty folders for settings and the app")
	os.Remove(inSite(w.dir, site, "conf"))
	requireReady(t, w, site, true, "and none for the settings")
}

func TestAProjectThatNeverRanIsNotHeld(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	requireReady(t, w, mysqlSite(t, w.dir, func(m *store.Meta) { m.Container.AppliedAt = nil }), true, "never started")
	requireReady(t, w, mysqlSite(t, w.dir, func(m *store.Meta) { m.Container.Services = m.Container.Services[:1] }), true, "without a database")
	requireReady(t, w, mysqlSite(t, w.dir, func(m *store.Meta) { m.Container.Services[1].Volumes = nil }), true, "with a database in no folder")
	requireReady(t, w, mysqlSite(t, w.dir, func(m *store.Meta) { m.Mode, m.Container = store.ModeWebserver, nil }), true, "a file site")
	requireReady(t, w, mysqlSite(t, w.dir, func(m *store.Meta) {
		m.Mode, m.Container.Enabled, m.Container.Services = store.ModeWebserver, false, nil
	}), true, "a site that left container mode")
	requireReady(t, w, ids.New(), true, "no such site")
}

// "Unknown" holds a site back as well.
func TestWhatCannotBeReadHoldsTheSiteBack(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	site := mysqlSite(t, w.dir)
	putFile(t, inSite(w.dir, site, "db", "ibdata1"), "x")
	putFile(t, filepath.Join(w.dir, "cluster", "node", "replicas", site), "no folder")
	if ready, err := w.node.siteReady(site); ready || err == nil {
		t.Errorf("a site whose records cannot be listed: %v, %v", ready, err)
	}
	if !w.node.ReplWriter().HeldBack(site) {
		t.Error("it is not held back")
	}
	w.node.heldRound()
	if held := w.node.HeldSites(); len(held) != 1 || held[0].Site != site || held[0].Folder != "" || held[0].Reason != dbreplica.ReasonUnreadable {
		t.Errorf("HeldSites = %+v", held)
	}

	if runtime.GOOS == "windows" {
		return // a path below a file is "not there" on Windows, not an error
	}
	empty := mysqlSite(t, w.dir)
	putFile(t, filepath.Join(w.dir, "cluster", "node", "databases", empty), "no folder")
	if ready, err := w.node.siteReady(empty); ready || err == nil {
		t.Errorf("a site nobody knows whether it was started: %v, %v", ready, err)
	}
}

const (
	composeWithDB    = "services:\n  app:\n    image: alpine-node-22\n  db:\n    image: mysql-8.4\n    environment:\n      MYSQL_ROOT_PASSWORD: x\n    volumes: ['db:/var/lib/mysql']\n"
	composeWithoutDB = "services:\n  app:\n    image: alpine-node-22\n"
)

// emptied is the state of a project whose start failed in a version that dropped
// the services then: it has run, and with what is gone.
func emptied(m *store.Meta) {
	m.Container.Status, m.Container.Message, m.Container.Services = store.ContainerError, "your plan could not be checked just now; retrying", nil
}

// "It has run, and nobody wrote down with what" is no word of a site without a
// database. The compose file tells, and without one nobody knows: that holds the
// site back on a node which an emergency made the writer.
func TestAProjectWithoutRecordedServicesIsAskedByItsComposeFile(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{ComposeServices: containers.ComposeServices})
	compose := func(site, text string) { putFile(t, inSite(w.dir, site, store.ComposeFile), text) }

	site := mysqlSite(t, w.dir, emptied)
	compose(site, composeWithDB)
	requireReady(t, w, site, false, "a database in its compose file, and nothing of it here")
	if held, err := heldFolders(w.dir, site, containers.ComposeServices); err != nil || len(held) != 1 || held[0].Folder != "db" || held[0].Reason != dbreplica.ReasonNoCopy {
		t.Errorf("held %+v, %v", held, err)
	}
	putFile(t, inSite(w.dir, site, "db", "ibdata1"), "x")
	requireReady(t, w, site, true, "with its database")

	site = mysqlSite(t, w.dir, emptied)
	compose(site, composeWithoutDB)
	requireReady(t, w, site, true, "no database in its compose file")

	unknown, sites := map[string]string{}, map[string][]string{}
	for why, prepare := range map[string]func(site string){
		"is missing":            func(string) {},
		"is not valid YAML":     func(site string) { compose(site, "services: [") },
		"Sitebin's images":      func(site string) { compose(site, strings.Replace(composeWithDB, "mysql-8.4", "mysql:8", 1)) },
		"is too large":          func(site string) { compose(site, composeWithoutDB+strings.Repeat("#", store.MaxComposeBytes)) },
		"is not a regular file": func(site string) { os.MkdirAll(inSite(w.dir, site, store.ComposeFile), 0o755) },
	} {
		site := mysqlSite(t, w.dir, emptied)
		putFile(t, inSite(w.dir, site, "db", "ibdata1"), "a database, or a part of one")
		prepare(site)
		requireReady(t, w, site, true, "had all along, its compose file "+why)
		unknown[site], sites[site] = why, nil
	}
	if err := dbreplica.SaveChecked(w.dir, dbreplica.Checked{Epoch: 1, Open: sites}); err != nil {
		t.Fatal(err)
	}
	for site, why := range unknown {
		requireReady(t, w, site, false, "since an emergency, its compose file "+why)
	}
	w.node.heldRound()
	out := statusText(t, w.dir)
	for _, h := range w.node.HeldSites() {
		why, was := unknown[h.Site]
		if !was || h.Folder != "" || h.Reason != dbreplica.ReasonUnknown || !strings.Contains(h.Error, store.ComposeFile) || !strings.Contains(h.Error, why) || h.Since.IsZero() {
			t.Errorf("%+v, want its compose file %q", h, why)
		}
		delete(unknown, h.Site)
		if !strings.Contains(out, h.Site+": "+dbreplica.ReasonUnknown.Text()+": "+h.Error) {
			t.Errorf("status does not say %+v:\n%s", h, out)
		}
	}
	if len(unknown) != 0 {
		t.Errorf("not listed: %v", unknown)
	}
}

// Without anybody who reads a compose file, it tells nothing.
func TestNobodyReadsTheComposeFile(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	site := mysqlSite(t, w.dir, emptied)
	putFile(t, inSite(w.dir, site, store.ComposeFile), composeWithoutDB)
	if err := dbreplica.SaveChecked(w.dir, dbreplica.Checked{Epoch: 1, Open: map[string][]string{site: nil}}); err != nil {
		t.Fatal(err)
	}
	requireReady(t, w, site, false, "with nobody to read the file")

	// Nor does a note that cannot be read.
	other := mysqlSite(t, w.dir, emptied)
	requireReady(t, w, other, true, "had all along")
	putFile(t, filepath.Join(w.dir, "cluster", "node", "databases", "checked.json"), "{")
	requireReady(t, w, other, false, "with a note that cannot be read")
	w.node.heldRound()
	if held := w.node.HeldSites(); len(held) != 2 || !strings.Contains(held[0].Error, "checked.json") {
		t.Errorf("HeldSites = %+v", held)
	}
}

// becomes makes the node of dir the writer of a further epoch through kind, as
// what ended before its next start leaves it.
func becomes(t *testing.T, dir, kind string) (epoch uint64) {
	t.Helper()
	rewriteState(t, dir, func(s *State) {
		if s.Epoch++; kind == KindResume {
			s.Epoch++
		}
		epoch, s.Revision = s.Epoch, 1
		s.History = append(s.History, EpochEntry{Epoch: epoch, Writer: s.Writer, Kind: kind, At: time.Now()})
	})
	if kind == KindPromote || kind == KindSwitchover {
		if err := writeMarker(dir, PromotedFile, promotedMarker{Epoch: epoch}); err != nil {
			t.Fatal(err)
		}
	}
	return epoch
}

// aWriter is the folder of a one-node cluster whose node became the writer
// through kind and has not started since.
func aWriter(t *testing.T, kind string) string {
	t.Helper()
	dir := t.TempDir()
	if _, err := Init(dir, InitOptions{Name: "node-a", Address: "127.0.0.1:7001", Now: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, dir)
	if kind != KindInit {
		becomes(t, dir, kind)
	}
	return dir
}

// starts opens the node of dir up to where it could answer, looks at it, and
// ends it; booted says that it came up, or else it fails right after.
func starts(t *testing.T, dir string, booted bool, look func(n *Node)) error {
	t.Helper()
	n, err := Open(dir, Config{Listen: "127.0.0.1:7001"}, Options{Logger: quietLogger(), fingerprint: testFingerprint(), ComposeServices: containers.ComposeServices})
	if err != nil {
		t.Fatal(err)
	}
	defer n.closeReplication()
	if err := n.prepareReplication(); err != nil {
		return err
	}
	if look != nil {
		look(n)
	}
	if booted {
		n.consumePromotion()
	}
	return nil
}

// notedDown reports whether the site has a record of a database that is not here.
func notedDown(t *testing.T, dir, site string) bool {
	t.Helper()
	r, ok, err := dbreplica.Load(dir, site, "db")
	if err != nil {
		t.Fatal(err)
	}
	return ok && !r.Files && r.State == dbreplica.None && r.Reason == dbreplica.ReasonNoCopy
}

// What shows that a database is missing here can change any minute: its owner
// writes another compose file, a start of the project fails, or it makes a new
// database. So a node that an emergency made the writer writes it down before it
// answers anybody.
func TestAMissingDatabaseIsNotedDownBeforeTheFirstAnswer(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindPromote, KindRestore} {
		dir := aWriter(t, kind)
		recorded, compose, files, whole := mysqlSite(t, dir), mysqlSite(t, dir, emptied), mysqlSite(t, dir), mysqlSite(t, dir)
		putFile(t, inSite(dir, compose, store.ComposeFile), composeWithDB)
		saveRecord(t, dir, files, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Reason: dbreplica.ReasonNotInnoDB, Old: "d-89abcdef"})
		putFile(t, inSite(dir, whole, "db", "ibdata1"), "x")
		// The clock of the node that started it was ahead.
		ahead := mysqlSite(t, dir, func(m *store.Meta) { at := time.Now().Add(time.Hour).UTC(); m.Container.AppliedAt = &at })

		if err := starts(t, dir, true, func(n *Node) {
			for what, site := range map[string]string{"recorded": recorded, "in the compose file": compose, "complete, by its record": files, "with a clock that was ahead": ahead} {
				r, ok, err := dbreplica.Load(dir, site, "db")
				if err != nil || !ok || r.Service != "db" || r.Use != dbreplica.UseFiles || r.Files || r.State != dbreplica.None || r.Reason != dbreplica.ReasonNoCopy || r.Since.IsZero() || r.Since.After(time.Now()) {
					t.Errorf("%s, %s: %+v, %v, %v", kind, what, r, ok, err)
				}
				if site == files && r.Old != "d-89abcdef" {
					t.Errorf("%s, %s: the record lost its old copy: %+v", kind, what, r)
				}
			}
			if r, ok, err := dbreplica.Load(dir, whole, "db"); ok || err != nil {
				t.Errorf("%s, a site with its database: %+v, %v, %v", kind, r, ok, err)
			}

			// Whatever happens now, they stay held.
			putFile(t, inSite(dir, compose, store.ComposeFile), composeWithoutDB)
			rewriteSite(t, dir, recorded, emptied)
			putFile(t, inSite(dir, recorded, store.ComposeFile), composeWithoutDB)
			putFile(t, inSite(dir, files, "db", "ibdata1"), "the first file of a new, empty database")
			for what, site := range map[string]string{"another compose file": compose, "a failed start": recorded, "a new database": files} {
				if ready, err := n.siteReady(site); ready || err != nil {
					t.Errorf("%s, after %s: ready %v, %v", kind, what, ready, err)
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
	}
}

// A dump that a restore handed over makes the database at the project's next
// start: a record would keep that from happening. One that the site's settings do
// not name, or no longer, makes nothing.
func TestADatabaseWhoseDumpWaitsIsNotNotedDown(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindRestore)
	at := time.Now().Add(-time.Hour).Truncate(time.Second).UTC()
	restored := func(service string) func(*store.Meta) {
		return func(m *store.Meta) { m.Container.Restoring = map[string]time.Time{service: at} }
	}
	dump := func(site, name, text string) {
		p := filepath.Join(dir, "db-restore", site, name)
		putFile(t, p, text)
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	waits, other, given, left := mysqlSite(t, dir, restored("db")), mysqlSite(t, dir, restored("another")), mysqlSite(t, dir, restored("db")), mysqlSite(t, dir)
	dump(waits, "db.mysql.sql", "-- a dump")
	dump(other, "another.mysql.sql", "-- a dump")
	dump(given, "db.mysql.sql", "-- a dump")
	dump(left, "db.mysql.sql", "-- a dump that a start on another node has dealt with")
	e, _ := dbdump.ParseName("db.mysql.sql")
	if err := dbdump.WriteNote(filepath.Join(dir, "db-restore", given), e, "it could not be loaded"); err != nil {
		t.Fatal(err)
	}
	if err := starts(t, dir, true, func(n *Node) {
		for site, want := range map[string]bool{waits: false, other: true, given: true, left: true} {
			if _, ok, err := dbreplica.Load(dir, site, "db"); ok != want || err != nil {
				t.Errorf("a record: %v, %v; want %v", ok, err, want)
			}
			if ready, err := n.siteReady(site); ready || err != nil {
				t.Errorf("the site is ready without its database: %v, %v", ready, err)
			}
		}
	}); err != nil {
		t.Fatal(err)
	}
}

// Files that a record calls complete, and that are not there, are no database,
// also when nothing else says that the site ever had one. The copy that they
// replaced may be the only one.
func TestACopyWithoutFilesHoldsTheSite(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	container := mysqlSite(t, dir, func(m *store.Meta) { m.Container.AppliedAt, m.Container.Services = nil, nil })
	static := mysqlSite(t, dir, func(m *store.Meta) { m.Mode = "" })
	for _, site := range []string{container, static} {
		saveRecord(t, dir, site, dbreplica.Record{Folder: "db", Service: "db", Files: true, State: dbreplica.None, Reason: dbreplica.ReasonOlderVersion, Old: "d-89abcdef", OldSince: time.Now()})
	}
	if held, err := heldFolders(dir, static, nil); len(held) > 0 || err != nil {
		t.Errorf("a static site: %+v, %v", held, err)
	}
	held, err := heldFolders(dir, container, nil)
	if err != nil || len(held) != 1 || held[0].Folder != "db" || held[0].Reason != dbreplica.ReasonOlderVersion || !held[0].NeedsForget {
		t.Errorf("held back: %+v, %v", held, err)
	}
	if err := dbreplica.SetStarted(dir, container, "db"); err != nil {
		t.Fatal(err)
	}
	if held, err := heldFolders(dir, container, nil); len(held) > 0 || err != nil {
		t.Errorf("by the operator's word it may start: %+v, %v", held, err)
	}
}

// The node looks once. From its first answer on, a folder with nothing in it may
// belong to a database that is just being made, or put back: that is no word of
// one that is only somewhere else, and a record would keep the site from the
// followers until a person comes.
func TestANewWriterLooksOnceForWhatItLacks(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	lost, repaired, mended, broken := mysqlSite(t, dir), mysqlSite(t, dir, emptied), mysqlSite(t, dir, emptied), mysqlSite(t, dir, emptied)
	for _, site := range []string{repaired, mended, broken} {
		putFile(t, inSite(dir, site, store.ComposeFile), "services: [")
	}
	putFile(t, inSite(dir, mended, "db", "ibdata1"), "x")
	open := func(want map[string][]string) {
		t.Helper()
		if c, ok, err := dbreplica.LoadChecked(dir); err != nil || !ok || c.Epoch != 2 || !reflect.DeepEqual(c.Open, want) {
			t.Errorf("the note: %+v, %v, %v; want %v", c, ok, err, want)
		}
	}
	// It crashes between the look and the end of its start, too.
	for _, booted := range []bool{false, true} {
		if err := starts(t, dir, booted, func(n *Node) {
			for _, site := range []string{lost, repaired, mended, broken} {
				if ready, err := n.siteReady(site); ready || err != nil {
					t.Errorf("%s: ready %v, %v", site, ready, err)
				}
			}
		}); err != nil {
			t.Fatal(err)
		}
		open(map[string][]string{repaired: {}, mended: {"db"}, broken: {}})
	}
	if !notedDown(t, dir, lost) || notedDown(t, dir, repaired) || notedDown(t, dir, mended) || notedDown(t, dir, broken) {
		t.Error("the first look wrote other records than the one it could")
	}

	// The next start looks at what the first could not tell, and at nothing else.
	fresh := mysqlSite(t, dir)
	putFile(t, inSite(dir, repaired, store.ComposeFile), composeWithDB)
	putFile(t, inSite(dir, mended, store.ComposeFile), composeWithDB)
	if err := starts(t, dir, true, func(n *Node) {
		if ready, err := n.siteReady(mended); !ready || err != nil {
			t.Errorf("a repaired site with its database: ready %v, %v", ready, err)
		}
	}); err != nil {
		t.Fatal(err)
	}
	open(map[string][]string{broken: {}})
	if notedDown(t, dir, fresh) || !notedDown(t, dir, repaired) || notedDown(t, dir, mended) {
		t.Errorf("records: of a new database %v, of one that is missing %v, of one that is here %v", notedDown(t, dir, fresh), notedDown(t, dir, repaired), notedDown(t, dir, mended))
	}

	// A resume goes on with the same databases. Another promotion does not.
	becomes(t, dir, KindResume)
	if err := starts(t, dir, true, nil); err != nil || notedDown(t, dir, fresh) {
		t.Errorf("after a resume: %v, a record of a new database: %v", err, notedDown(t, dir, fresh))
	}
	open(map[string][]string{broken: {}})
	becomes(t, dir, KindPromote)
	if err := starts(t, dir, true, nil); err != nil || !notedDown(t, dir, fresh) {
		t.Errorf("after another promotion: %v, a record: %v", err, notedDown(t, dir, fresh))
	}
}

// Of a site whose databases nobody knew at the look, the note keeps which of its
// folders had something then. Only that decides: neither a compose file that no
// longer names the database, nor files that came afterwards, let the site go.
func TestASiteNobodyKnewIsHeldUntilItsDatabaseIsKnownToHaveBeenHere(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	here, gone, none, replica, unread := mysqlSite(t, dir, emptied), mysqlSite(t, dir, emptied), mysqlSite(t, dir, emptied), mysqlSite(t, dir, emptied), mysqlSite(t, dir)
	for _, site := range []string{here, gone, none, replica} {
		putFile(t, inSite(dir, site, store.ComposeFile), "services: [")
	}
	putFile(t, inSite(dir, gone, "app", "index.js"), "x")
	putFile(t, inSite(dir, here, "db", "ibdata1"), "x")
	putFile(t, inSite(dir, unread, "db", "ibdata1"), "x")
	saveRecord(t, dir, replica, aReplica("db", time.Now()))
	meta := filepath.Join(dir, "sites", unread, "meta.json")
	was, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	putFile(t, meta, "{")

	all := []string{here, gone, none, replica, unread}
	want := func(n *Node, when string, ready ...string) {
		t.Helper()
		for i, site := range all {
			if got, err := n.siteReady(site); got != slices.Contains(ready, site) || err != nil && got {
				t.Errorf("%s: site %d is ready %v, %v", when, i, got, err)
			}
		}
	}
	if err := starts(t, dir, true, func(n *Node) {
		want(n, "at first")
		putFile(t, meta, string(was))
		want(n, "with a meta.json that can be read again", unread)
		for _, site := range all[:4] {
			putFile(t, inSite(dir, site, store.ComposeFile), composeWithoutDB)
		}
		want(n, "with a compose file that names no database", unread)
		out := statusText(t, dir)
		for _, want := range []string{gone + ": " + dbreplica.ReasonUnknown.Text() + ": ", "name no database", "so that it names every database of the site", "the file is right as it is"} {
			if !strings.Contains(out, want) {
				t.Errorf("status does not say %q:\n%s", want, out)
			}
		}
		for _, site := range all[:4] {
			putFile(t, inSite(dir, site, store.ComposeFile), composeWithDB)
		}
		want(n, "with one that names it", unread, here)
		putFile(t, inSite(dir, gone, "db", "ibdata1"), "the first file of a new, empty database")
		want(n, "with a new database", unread, here)
		// It may be whole, and it may never have been anywhere else.
		if out := statusText(t, dir); !strings.Contains(out, gone+"/db: it was not found in the site's files when this node became the writer") {
			t.Errorf("status:\n%s", out)
		}
		// What a record says of a folder goes for that folder.
		putFile(t, inSite(dir, replica, "db", "ibdata1"), "the whole database")
		if err := dbreplica.RemoveRecord(dir, replica, "db"); err != nil {
			t.Fatal(err)
		}
		want(n, "with the replica taken over", unread, here, replica)
	}); err != nil {
		t.Fatal(err)
	}

	// The next start gives what it can tell now a record, and nobody needs the
	// note for that site any more.
	if err := starts(t, dir, true, func(n *Node) { want(n, "after another start", unread, here, replica) }); err != nil {
		t.Fatal(err)
	}
	if !notedDown(t, dir, gone) || !notedDown(t, dir, none) || notedDown(t, dir, here) || notedDown(t, dir, replica) || notedDown(t, dir, unread) {
		t.Error("the next start wrote other records than the ones of the two databases that were not here")
	}
	for _, site := range []string{gone, none} {
		if out, err := forget(t, dir, "yes\n", site); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		requireHeld(t, dir, site, false, "after forget")
	}
}

// Every later start goes by what the first look saw: a file that came since makes
// no database one that was here, and one that was here and is gone now is not
// noted down as missing.
func TestLaterStartsGoByWhatTheFirstLookSaw(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	came, went := mysqlSite(t, dir, emptied), mysqlSite(t, dir, emptied)
	for _, site := range []string{came, went} {
		putFile(t, inSite(dir, site, store.ComposeFile), "services: [")
	}
	file := inSite(dir, went, "db", "ibdata1")
	putFile(t, file, "x")
	if err := starts(t, dir, true, nil); err != nil {
		t.Fatal(err)
	}

	putFile(t, inSite(dir, came, "db", "ibdata1"), "the first file of a new, empty database")
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	putFile(t, inSite(dir, went, store.ComposeFile), composeWithDB)
	if err := starts(t, dir, true, nil); err != nil {
		t.Fatal(err)
	}
	putFile(t, inSite(dir, came, store.ComposeFile), composeWithDB)
	requireHeld(t, dir, came, true, "with a file that came after the look")
	requireHeld(t, dir, went, true, "with an empty folder")
	if notedDown(t, dir, went) {
		t.Error("a database that was here has a record that says it was missing")
	}
	putFile(t, file, "x")
	requireHeld(t, dir, went, false, "with its database again")
}

// forget ends the hold of a site whose compose file names no database, too, and
// of one whose database came later, before any other start.
func TestForgetEndsWhatTheNoteHolds(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	no, later := mysqlSite(t, dir, emptied), mysqlSite(t, dir, emptied)
	for _, site := range []string{no, later} {
		putFile(t, inSite(dir, site, store.ComposeFile), "services: [")
	}
	if err := starts(t, dir, true, nil); err != nil {
		t.Fatal(err)
	}
	putFile(t, inSite(dir, no, store.ComposeFile), composeWithoutDB)
	putFile(t, inSite(dir, later, store.ComposeFile), composeWithDB)
	putFile(t, inSite(dir, later, "db", "ibdata1"), "new")
	for site, says := range map[string]string{no: "name no database", later: "the site's files have 1 file, 3 B of it"} {
		requireHeld(t, dir, site, true, "before forget")
		out, err := forget(t, dir, "yes\n", site)
		if err != nil || !strings.Contains(out, says) {
			t.Errorf("%v, want %q:\n%s", err, says, out)
		}
		requireHeld(t, dir, site, false, "after forget")
	}
}

// A node that did not become the writer in an emergency lacks nothing but what
// its records say: it had the databases all along, or confirmed only when it had
// everything the writer had.
func TestOnlyAnEmergencyLeavesDatabasesBehind(t *testing.T) {
	t.Parallel()
	for what, prepare := range map[string]func(dir string){
		"init":         func(string) {},
		"a switchover": func(dir string) { becomes(t, dir, KindSwitchover) },
		"a resume":     func(dir string) { becomes(t, dir, KindResume) },
		"a promotion that an older version finished": func(dir string) {
			becomes(t, dir, KindPromote)
			if _, err := takeMarker(dir, PromotedFile); err != nil {
				t.Fatal(err)
			}
		},
	} {
		dir := aWriter(t, KindInit)
		prepare(dir)
		site, broken := mysqlSite(t, dir), mysqlSite(t, dir, emptied)
		putFile(t, inSite(dir, broken, store.ComposeFile), "services: [")
		if err := starts(t, dir, true, func(n *Node) {
			// One bad edit of a file that never had a database keeps no site
			// from the followers.
			if ready, err := n.siteReady(broken); !ready || err != nil {
				t.Errorf("%s: a project with a broken compose file: ready %v, %v", what, ready, err)
			}
			if ready, err := n.siteReady(site); ready || err != nil {
				t.Errorf("%s: a database with nothing in its folder: ready %v, %v", what, ready, err)
			}
		}); err != nil {
			t.Fatal(err)
		}
		if notedDown(t, dir, site) || notedDown(t, dir, broken) {
			t.Errorf("%s: a record was written", what)
		}
		if c, ok, err := dbreplica.LoadChecked(dir); ok || err != nil {
			t.Errorf("%s: %+v, %v, %v", what, c, ok, err)
		}
	}
}

// What the node cannot find out before its first answer, it would never know
// again. So it does not start.
func TestANewWriterThatCannotLookDoesNotStart(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	site := mysqlSite(t, dir)
	sites := filepath.Join(dir, "sites")
	if err := os.Rename(sites, sites+".aside"); err != nil {
		t.Fatal(err)
	}
	putFile(t, sites, "no folder")
	if err := starts(t, dir, true, nil); err == nil || !strings.Contains(err.Error(), "does not start") {
		t.Errorf("without a list of the sites: %v", err)
	}
	if err := errors.Join(os.Remove(sites), os.Rename(sites+".aside", sites)); err != nil {
		t.Fatal(err)
	}
	note := filepath.Join(dir, "cluster", "node", "databases")
	putFile(t, note, "no folder")
	if err := starts(t, dir, true, nil); err == nil || !strings.Contains(err.Error(), "does not start") {
		t.Errorf("without its note: %v", err)
	}
	if err := os.Remove(note); err != nil {
		t.Fatal(err)
	}

	// Each way out is in the error.
	for _, broken := range []string{sites, note} {
		aside := broken + ".aside"
		if err := os.Rename(broken, aside); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		putFile(t, broken, "no folder")
		err := starts(t, dir, true, nil)
		for _, want := range []string{"does not start. Repair that on this node", "`sitebin cluster promote --accept-loss` on another node", "SITEBIN_CLUSTER_STALE_AFTER"} {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("the error does not say %q: %v", want, err)
			}
		}
		if err := os.Remove(broken); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(aside, broken); err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
	}

	// With a note it cannot read it looks again: better a record too many.
	putFile(t, filepath.Join(note, "checked.json"), "{")
	if err := starts(t, dir, true, nil); err != nil || !notedDown(t, dir, site) {
		t.Errorf("with a broken note: %v, a record: %v", err, notedDown(t, dir, site))
	}
	if c, ok, err := dbreplica.LoadChecked(dir); err != nil || !ok || c.Epoch != 2 {
		t.Errorf("the note: %+v, %v, %v", c, ok, err)
	}
}

// A marker of the promotion that cannot be read stops nobody, and is no word of
// an older version.
func TestABrokenPromotionMarkerMeansThatTheNodeLooks(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	site := mysqlSite(t, dir)
	putFile(t, filepath.Join(dir, filepath.FromSlash(PromotedFile)), "{")
	if err := starts(t, dir, true, nil); err != nil || !notedDown(t, dir, site) {
		t.Errorf("%v, a record: %v", err, notedDown(t, dir, site))
	}
}

// A promotion's marker goes once the node is up. A node without it has been up,
// whatever became of its note, so it starts also when it can write no other one.
// After a restore nothing says so.
func TestAWriterThatHasBeenUpStartsWithABrokenNote(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{KindPromote, KindRestore} {
		dir := aWriter(t, kind)
		site := mysqlSite(t, dir, emptied)
		putFile(t, inSite(dir, site, store.ComposeFile), "services: [")
		note := filepath.Join(dir, "cluster", "node", "databases", "checked.json")
		broken := func() {
			t.Helper()
			if err := errors.Join(os.RemoveAll(note), os.MkdirAll(filepath.Join(note, "no file"), 0o755)); err != nil {
				t.Fatal(err)
			}
		}
		broken()
		if err := starts(t, dir, true, nil); err == nil || !strings.Contains(err.Error(), "does not start") {
			t.Errorf("%s, never up: %v", kind, err)
		}
		if err := os.RemoveAll(note); err != nil {
			t.Fatal(err)
		}
		if err := starts(t, dir, true, nil); err != nil {
			t.Fatal(err)
		}
		broken()
		err := starts(t, dir, true, func(n *Node) {
			if ready, _ := n.siteReady(site); ready {
				t.Errorf("%s: a site of which nobody knows the databases is ready", kind)
			}
		})
		if (err == nil) != (kind == KindPromote) {
			t.Errorf("%s, has been up: %v", kind, err)
		}
	}
}

// A writer that has been up in this epoch starts again also when its note cannot
// be written: the one that is there holds as much, or more. It writes none that
// says the same.
func TestAWriterThatHasLookedStartsWithoutWritingItsNote(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	site := mysqlSite(t, dir, emptied)
	if err := starts(t, dir, true, nil); err != nil {
		t.Fatal(err)
	}
	folder := filepath.Join(dir, "cluster", "node", "databases")
	was, err := os.Stat(filepath.Join(folder, "checked.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := starts(t, dir, true, nil); err != nil {
		t.Fatal(err)
	}
	if is, err := os.Stat(filepath.Join(folder, "checked.json")); err != nil || !os.SameFile(was, is) {
		t.Errorf("the note was written again, %v", err)
	}
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a folder this user cannot write to")
	}
	putFile(t, inSite(dir, site, store.ComposeFile), composeWithDB) // so there is something to write
	if err := os.Chmod(folder, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(folder, 0o700) })
	if err := starts(t, dir, true, nil); err != nil || !notedDown(t, dir, site) {
		t.Errorf("with a note that cannot be written: %v, a record: %v", err, notedDown(t, dir, site))
	}
	requireHeld(t, dir, site, true, "with the note as it was")
}

// An owner adds a database to a project that has run for long. Until MySQL has
// written its first file, the folder is empty, as when somebody moves the files
// away for a moment. A round in that time writes nothing that outlasts it.
func TestARoundWritesNothingDown(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{ComposeServices: containers.ComposeServices})
	added, moved := mysqlSite(t, w.dir), mysqlSite(t, w.dir)
	putFile(t, inSite(w.dir, moved, "db", "ibdata1"), "x")
	w.node.heldRound()
	requireReady(t, w, added, false, "while its image is pulled")
	requireReady(t, w, moved, true, "with its database")
	if err := os.Rename(inSite(w.dir, moved, "db"), inSite(w.dir, moved, "db.aside")); err != nil {
		t.Fatal(err)
	}
	w.node.heldRound()
	requireReady(t, w, moved, false, "while its folder is away")
	if held := w.node.HeldSites(); len(held) != 2 {
		t.Errorf("HeldSites = %+v", held)
	}
	if err := os.Rename(inSite(w.dir, moved, "db.aside"), inSite(w.dir, moved, "db")); err != nil {
		t.Fatal(err)
	}
	putFile(t, inSite(w.dir, added, "db", "ibdata1"), "x")
	requireReady(t, w, added, true, "with its first files")
	requireReady(t, w, moved, true, "with its database again")
	if notedDown(t, w.dir, added) || notedDown(t, w.dir, moved) {
		t.Error("a round wrote a record")
	}
	w.node.heldRound()
	if held := w.node.HeldSites(); len(held) != 0 {
		t.Errorf("HeldSites = %+v", held)
	}
}

// The look gives no record to what somebody forgot meanwhile in a process of
// its own.
func TestTheLookLeavesWhatWasForgottenAlone(t *testing.T) {
	t.Parallel()
	dir := aWriter(t, KindPromote)
	site, one, all := mysqlSite(t, dir), mysqlSite(t, dir), mysqlSite(t, dir)
	list, err := listHeld(dir, containers.ComposeServices, false, time.Time{}, time.Now())
	if err != nil || len(list) != 3 {
		t.Fatalf("%+v, %v", list, err)
	}
	if err := dbreplica.SetStarted(dir, one, "db"); err != nil {
		t.Fatal(err)
	}
	if err := dbreplica.SetSiteStarted(dir, all); err != nil {
		t.Fatal(err)
	}
	if open, err := recordMissing(dir, list, time.Now()); err != nil || len(open) != 0 {
		t.Fatalf("%v, %v", open, err)
	}
	if !notedDown(t, dir, site) || notedDown(t, dir, one) || notedDown(t, dir, all) {
		t.Errorf("a record: %v; of one forgotten meanwhile: %v, %v", notedDown(t, dir, site), notedDown(t, dir, one), notedDown(t, dir, all))
	}
	if out, err := forget(t, dir, "yes\n", site); err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	if err := starts(t, dir, true, func(n *Node) {
		if ready, err := n.siteReady(site); !ready || err != nil {
			t.Errorf("after it was forgotten: ready %v, %v", ready, err)
		}
	}); err != nil || notedDown(t, dir, site) {
		t.Errorf("%v, a record: %v", err, notedDown(t, dir, site))
	}
}

// A site nobody can read is held back, so it is named, too, and nothing says that
// it is ready.
func TestASiteWhoseStateCannotBeReadStaysNamed(t *testing.T) {
	t.Parallel()
	var clk offsetClock
	w := loggedWriter(t, &clk, Options{ComposeServices: containers.ComposeServices})
	plain, replica := mysqlSite(t, w.dir), mysqlSite(t, w.dir)
	saveRecord(t, w.dir, replica, aReplica("db", time.Now()))
	w.node.heldRound()
	if held := w.node.HeldSites(); len(held) != 2 {
		t.Fatalf("HeldSites = %+v", held)
	}
	for _, site := range []string{plain, replica} {
		if err := dbreplica.RemoveRecord(w.dir, plain, "db"); err != nil {
			t.Fatal(err)
		}
		putFile(t, filepath.Join(w.dir, "sites", site, "meta.json"), "{")
	}
	clk.off.Store(int64(3 * time.Minute))
	w.node.heldRound()
	got := map[string]string{}
	for _, h := range w.node.HeldSites() {
		got[h.Site+"/"+h.Folder] = string(h.Reason)
		if (h.Error != "") != (h.Folder == "") || h.Folder == "" && !strings.Contains(h.Error, "sites/"+h.Site+"/meta.json") {
			t.Errorf("%+v", h)
		}
		if h.Folder == "" && h.Since.Before(clk.Now().Add(-time.Minute)) {
			t.Errorf("%s since %s, though nothing says so", h.Site, h.Since)
		}
	}
	want := map[string]string{plain + "/": "unreadable", replica + "/": "unreadable", replica + "/db": "taking-over"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("HeldSites = %v, want %v", got, want)
	}
	if strings.Contains(w.logs.String(), "no longer held back") {
		t.Errorf("a site is said to be ready:\n%s", w.logs.String())
	}
	if lines := heldLines(w, plain); len(lines) != 2 || !strings.Contains(lines[1], "meta.json") {
		t.Errorf("logged %q", lines)
	}
	if out := statusText(t, w.dir); !strings.Contains(out, plain+": "+dbreplica.ReasonUnreadable.Text()+": ") || !strings.Contains(out, "meta.json") || !strings.Contains(out, "repair on this node first") || strings.Contains(out, "replica forget") {
		t.Errorf("status:\n%s", out)
	}
}

// The first request a writer answers must find the hook: a follower may ask
// before anything of the containers runs, and with containers off nothing of
// them ever does.
func TestTheHookIsSetBeforeTheFirstAnswer(t *testing.T) {
	t.Parallel()
	for _, off := range []bool{false, true} {
		dir := t.TempDir()
		ln := listenLoopback(t)
		defer ln.Close()
		if _, err := Init(dir, InitOptions{Name: "node-a", Address: ln.Addr().String(), Now: time.Now()}); err != nil {
			t.Fatal(err)
		}
		writeSecret(t, dir)
		site := mysqlSite(t, dir)
		n, err := Open(dir, Config{Listen: ln.Addr().String()}, Options{Logger: quietLogger(), fingerprint: testFingerprint(), ContainersOff: off})
		if err != nil {
			t.Fatal(err)
		}
		if err := n.prepareReplication(); err != nil {
			t.Fatal(err)
		}
		if !n.ReplWriter().HeldBack(site) {
			t.Errorf("containers off %v: the site is not held back right after prepareReplication", off)
		}
		n.closeReplication()
	}
}

func heldLines(n *testNode, site string) []string {
	var out []string
	for line := range strings.SplitSeq(n.logs.String(), "\n") {
		if strings.Contains(line, "a site is held back from the followers:") && strings.Contains(line, site) {
			out = append(out, line)
		}
	}
	return out
}

// loggedWriter is newWriter with its log kept and a clock that can be moved.
func loggedWriter(t *testing.T, clk *offsetClock, o Options) *testNode {
	t.Helper()
	logs := &syncBuf{}
	o.Logger, o.Now = slog.New(slog.NewTextHandler(logs, nil)), clk.Now
	w := newWriter(t, "node-a", o)
	w.logs = logs
	return w
}

func TestAHeldSiteIsNamed(t *testing.T) {
	t.Parallel()
	var clk offsetClock
	w := loggedWriter(t, &clk, Options{})
	taking, ready := mysqlSite(t, w.dir), mysqlSite(t, w.dir)
	putFile(t, inSite(w.dir, ready, "db", "ibdata1"), "x")
	saveRecord(t, w.dir, taking, aReplica("db", time.Now()))
	gone := ids.New() // its site was deleted, and the clean-up has not come by
	saveRecord(t, w.dir, gone, aReplica("db", time.Now()))

	w.node.heldRound()
	lines := heldLines(w, taking)
	if len(lines) != 1 || !strings.Contains(lines[0], "level=WARN") || !strings.Contains(lines[0], "folder=db") || !strings.Contains(lines[0], dbreplica.ReasonTakingOver.Text()) {
		t.Fatalf("the first round logged %q", lines)
	}
	if n := len(heldLines(w, ready)) + len(heldLines(w, gone)); n != 0 {
		t.Errorf("%d lines name a site that is not held back", n)
	}
	for _, step := range []struct {
		after time.Duration
		lines int
	}{{time.Minute, 1}, {59 * time.Minute, 1}, {time.Hour, 2}, {90 * time.Minute, 2}, {2 * time.Hour, 3}} {
		clk.off.Store(int64(step.after))
		w.node.heldRound()
		if n := len(heldLines(w, taking)); n != step.lines {
			t.Errorf("after %s: %d lines, want %d", step.after, n, step.lines)
		}
	}
	// Another reason is news.
	putFile(t, recordPath(w.dir, taking, "db"), "{")
	w.node.heldRound()
	if lines := heldLines(w, taking); len(lines) != 4 || !strings.Contains(lines[3], dbreplica.ReasonUnreadable.Text()) {
		t.Errorf("with another reason: %q", lines)
	}
	if held := w.node.HeldSites(); len(held) != 1 || held[0].Site != taking || held[0].Folder != "db" || held[0].Reason != dbreplica.ReasonUnreadable {
		t.Errorf("HeldSites = %+v", held)
	}

	rep, err := Status(w.dir, containers.ComposeServices)
	if err != nil || len(rep.Held) != 1 || rep.Held[0].Site != taking || rep.Held[0].Reason != dbreplica.ReasonUnreadable {
		t.Errorf("Status: %+v, %v", rep.Held, err)
	}
	out := statusText(t, w.dir)
	if !strings.Contains(out, taking+"/db: "+dbreplica.ReasonUnreadable.Text()) || !strings.Contains(out, "replica forget <site>") || strings.Contains(out, ready) || strings.Contains(out, gone) {
		t.Errorf("status:\n%s", out)
	}
}

// Status says it on a node that does not run as well, as JSON too, and nothing
// of the kind on a follower or when no site is held back.
func TestStatusNamesHeldSites(t *testing.T) {
	t.Parallel()
	f := newFixture(t, "node-a", "node-b")
	w := f.dir["node-a"]
	if out := statusText(t, w); strings.Contains(out, "held back") {
		t.Errorf("no site is held back:\n%s", out)
	}
	since := time.Now().Add(time.Hour) // from a clock that was wrong
	site, ahead := mysqlSite(t, w), mysqlSite(t, w)
	saveRecord(t, w, ahead, aReplica("db", since))
	var rep struct {
		Held []struct{ Site, Folder, Reason, Since string }
	}
	if err := json.Unmarshal([]byte(statusText(t, w, "--json")), &rep); err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, h := range rep.Held {
		got[h.Site+"/"+h.Folder] = h.Reason
		if (h.Since == "") != (h.Site == ahead) {
			t.Errorf("%s since %q", h.Site, h.Since)
		}
	}
	if want := map[string]string{site + "/db": "no-copy", ahead + "/db": "taking-over"}; !reflect.DeepEqual(got, want) {
		t.Errorf("--json names %v, want %v", got, want)
	}

	saveRecord(t, f.dir["node-b"], mysqlSite(t, f.dir["node-b"]), aReplica("db", time.Now()))
	if out := statusText(t, f.dir["node-b"]) + statusText(t, f.dir["node-b"], "--json"); strings.Contains(out, "held") {
		t.Errorf("a follower holds nothing back:\n%s", out)
	}

	if err := os.RemoveAll(filepath.Join(w, "sites")); err != nil {
		t.Fatal(err)
	}
	putFile(t, filepath.Join(w, "sites"), "no folder")
	if out := statusText(t, w); !strings.Contains(out, "cannot be told") {
		t.Errorf("when the sites cannot be listed:\n%s", out)
	}
}

// Somebody puts a database back by hand. The record still holds the site: nobody
// but them knows that the files are whole. So status and forget say what is to
// be done then, and do not send the operator to another node's older copy.
func TestFilesThatWerePutBackAreTheOperatorsWord(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	back, lost, plain, unknown := mysqlSite(t, dir), mysqlSite(t, dir), mysqlSite(t, dir), mysqlSite(t, dir, emptied)
	saveRecord(t, dir, back, noCopy(time.Now(), time.Time{}))
	saveRecord(t, dir, lost, noCopy(time.Now(), time.Time{}))
	putFile(t, inSite(dir, unknown, store.ComposeFile), "services: [")
	if err := dbreplica.SaveChecked(dir, dbreplica.Checked{Epoch: 1, Open: map[string][]string{unknown: nil}}); err != nil {
		t.Fatal(err)
	}
	line := func(out, of string) string {
		for l := range strings.SplitSeq(out, "\n") {
			if strings.Contains(l, of) {
				return l
			}
		}
		t.Errorf("status does not say %q:\n%s", of, out)
		return ""
	}
	out := statusText(t, dir)
	for of, sites := range map[string][]string{
		"as soon as its folder has a file":             {plain},
		"copy all of it to another folder":             {plain},
		"remove the empty one":                         {plain},
		"repair its sitebin-container-compose.yaml":    {unknown},
		"also not once its files are put back by hand": {back, lost},
		"start without it":                             {back, lost, plain},
	} {
		l := line(out, of)
		for _, site := range []string{back, lost, plain, unknown} {
			if strings.Contains(l, site) != slices.Contains(sites, site) {
				t.Errorf("the line that says %q names other sites than %v:\n%s", of, sites, out)
			}
		}
	}

	putFile(t, inSite(dir, back, "db", "ibdata1"), strings.Repeat("x", 3000))
	putFile(t, inSite(dir, back, "db", "app", "t.ibd"), "x")
	requireHeld(t, dir, back, true, "with its files again")
	out = statusText(t, dir)
	if l := line(out, back+"/db: "); !strings.Contains(l, "2 files, 2.9 KB") {
		t.Errorf("status does not say what the folder has: %q", l)
	}
	if l := line(out, "`sitebin cluster replica forget <site>` on this node lets the site start from them"); !strings.Contains(l, back) || strings.Contains(l, lost) {
		t.Errorf("status:\n%s", out)
	}
	if l := line(out, "start without it"); strings.Contains(l, back) {
		t.Errorf("a site whose files are back starts without its database:\n%s", out)
	}
	var rep struct {
		Held []struct {
			Site        string
			Files       int
			Bytes       int64
			NeedsForget bool `json:"needs_forget"`
		}
	}
	if err := json.Unmarshal([]byte(statusText(t, dir, "--json")), &rep); err != nil || len(rep.Held) != 4 {
		t.Fatalf("%+v, %v", rep, err)
	}
	for _, h := range rep.Held {
		if h.NeedsForget != (h.Site == back || h.Site == lost) || (h.Files == 2 && h.Bytes == 3001) != (h.Site == back) {
			t.Errorf("--json: %+v", h)
		}
	}

	out, err := forget(t, dir, "yes\n", back)
	if err != nil || strings.Contains(out, "accept-loss") || strings.Contains(out, "without it") {
		t.Errorf("forget of a database whose files are back: %v\n%s", err, out)
	}
	for _, want := range []string{"the project starts from them", "are not the whole database", "answer no"} {
		if !strings.Contains(out, want) {
			t.Errorf("forget does not say %q:\n%s", want, out)
		}
	}
	requireHeld(t, dir, back, false, "after forget")
	if out, _ := forget(t, dir, "no\n", lost); !strings.Contains(out, "promote --accept-loss") || strings.Contains(out, "whole database") {
		t.Errorf("forget of a database that is not here:\n%s", out)
	}
}

// With containers off, this node has the whole database, and only does not move
// it. So nothing says that it happens by itself, or that the database is lost.
func TestAReplicaThatNothingMovesHasItsOwnWay(t *testing.T) {
	t.Parallel()
	dir := newFixture(t, "node-a", "node-b").dir["node-a"]
	site, filled := mysqlSite(t, dir), mysqlSite(t, dir)
	putFile(t, inSite(dir, filled, "db", "ibdata1"), "an old file")
	putFile(t, filepath.Join(dir, filepath.FromSlash(PeersFile)), `{"containers_off":true}`)
	for _, s := range []string{site, filled} {
		saveRecord(t, dir, s, aReplica("db", time.Now()))
		putFile(t, copyPath(dir, s, "d-0123abcd/ibdata1"), "the whole database")
	}
	out := statusText(t, dir)
	named := 0
	for l := range strings.SplitSeq(out, "\n") {
		if strings.Contains(l, "with SITEBIN_CONTAINERS on, ") {
			named++
			for _, want := range []string{site, filled, "by itself", "`sitebin cluster replica forget <site>` on this node", "keeps the replica as a copy"} {
				if !strings.Contains(l, want) {
					t.Errorf("%q does not say %q", l, want)
				}
			}
		} else if strings.Contains(l, "by itself") || strings.Contains(l, "without it") || strings.Contains(l, "has files, and only you") {
			t.Errorf("not true of a complete replica: %q", l)
		}
	}
	if named != 1 {
		t.Errorf("status:\n%s", out)
	}
	for _, s := range []string{site, filled} {
		out, err := forget(t, dir, "no\n", s)
		if err == nil || strings.Contains(out, "accept-loss") || strings.Contains(out, "put the whole one there") || !strings.Contains(out, "With SITEBIN_CONTAINERS on, ") {
			t.Errorf("forget: %v\n%s", err, out)
		}
	}
}

func statusText(t *testing.T, dir string, args ...string) string {
	t.Helper()
	var out strings.Builder
	if err := cliStatus(dir, containers.ComposeServices, &out, args); err != nil {
		t.Fatal(err)
	}
	return out.String()
}

// How long a site has been held back is on the disk. A node that starts again
// and again must not begin at zero each time, or nobody would ever be told; nor
// does it count the time in which it was a follower and held nothing back.
func TestTheTenMinutesSurviveARestart(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	st, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	begun := st.History[0].At
	taken := begun.Add(3 * time.Minute)
	record, empty, old, future := mysqlSite(t, w.dir), mysqlSite(t, w.dir), mysqlSite(t, w.dir), mysqlSite(t, w.dir)
	saveRecord(t, w.dir, record, aReplica("db", taken))
	saveRecord(t, w.dir, old, aReplica("db", begun.Add(-100*time.Hour)))
	saveRecord(t, w.dir, future, aReplica("db", begun.Add(100*time.Hour)))
	putFile(t, inSite(w.dir, empty, "db"), "")
	if err := os.Chtimes(inSite(w.dir, empty, "db"), taken, taken); err != nil {
		t.Fatal(err)
	}
	now := begun.Add(20 * time.Minute)
	want := map[string]time.Time{record: taken, empty: taken, old: begun, future: {}}
	for range 2 {
		list, err := listHeld(w.dir, nil, false, writerSince(st, st.Writer), now)
		got := map[string]time.Time{}
		for _, h := range list {
			got[h.Site] = h.Since
		}
		if err != nil || len(got) != len(want) {
			t.Fatalf("%+v, %v", list, err)
		}
		for site, at := range want {
			if !got[site].Equal(at) {
				t.Errorf("%s since %s, want %s", site, got[site], at)
			}
		}
	}

	// Several epochs of one node are one time as the writer.
	hist := State{History: []EpochEntry{{Epoch: 1, Writer: "a", At: begun}, {Epoch: 2, Writer: "b", At: begun.Add(1)}, {Epoch: 3, Writer: "a", At: begun.Add(2)}, {Epoch: 5, Writer: "a", At: begun.Add(3)}}}
	if at := writerSince(hist, "a"); !at.Equal(begun.Add(2)) {
		t.Errorf("the writer since %s", at)
	}
	if at := writerSince(State{}, "a"); !at.IsZero() {
		t.Errorf("without a history: %s", at)
	}
}

func TestContainersOffIsNamedAsTheReason(t *testing.T) {
	t.Parallel()
	var clk offsetClock
	w := loggedWriter(t, &clk, Options{ContainersOff: true})
	replica, lost := mysqlSite(t, w.dir), mysqlSite(t, w.dir)
	saveRecord(t, w.dir, replica, aReplica("db", time.Now()))
	w.node.heldRound()
	want := map[string]dbreplica.Reason{replica: dbreplica.ReasonContainersOff, lost: dbreplica.ReasonNoCopy} // containers would not bring that one back
	got := map[string]dbreplica.Reason{}
	for _, h := range w.node.HeldSites() {
		got[h.Site] = h.Reason
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("HeldSites = %v, want %v", got, want)
	}
	if lines := heldLines(w, replica); len(lines) != 1 || !strings.Contains(lines[0], "SITEBIN_CONTAINERS") {
		t.Errorf("logged %q", lines)
	}
	// The command runs in a process of its own and asks what the node runs with.
	if err := w.node.writePeers(); err != nil {
		t.Fatal(err)
	}
	if out := statusText(t, w.dir); !strings.Contains(out, replica+"/db: "+dbreplica.ReasonContainersOff.Text()) {
		t.Errorf("status:\n%s", out)
	}
}

// What makes a site ready may run in another process, which cannot mark it.
func TestASiteThatBecomesReadyIsAskedForAtOnce(t *testing.T) {
	t.Parallel()
	var clk offsetClock
	w := loggedWriter(t, &clk, Options{})
	site := mysqlSite(t, w.dir)
	marks := func() (n int) {
		t.Helper()
		if err := w.node.Journal().Flush(); err != nil {
			t.Fatal(err)
		}
		recs, _, err := w.node.Journal().After(journal.Position{Epoch: w.node.Journal().Epoch()}, 1000)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range recs {
			if r.Unit == store.SiteUnit(site) {
				n++
			}
		}
		return n
	}
	w.node.heldRound()
	w.node.heldRound()
	if n := marks(); n != 0 {
		t.Errorf("%d marks while it is held back", n)
	}
	if err := errors.Join(dbreplica.SetStarted(w.dir, site, "db"), dbreplica.RemoveRecord(w.dir, site, "db")); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		w.node.heldRound()
		if n := marks(); n != 1 {
			t.Errorf("%d marks once it is ready, want 1", n)
		}
	}
	if held := w.node.HeldSites(); len(held) != 0 || strings.Count(w.logs.String(), "no longer held back") != 1 {
		t.Errorf("HeldSites = %+v\n%s", held, w.logs.String())
	}

	// Whoever finishes a take-over says so at once, and only once.
	saveRecord(t, w.dir, site, aReplica("db", time.Now()))
	w.node.heldRound()
	if err := dbreplica.RemoveRecord(w.dir, site, "db"); err != nil {
		t.Fatal(err)
	}
	w.node.MarkSiteReady(site)
	if held := w.node.HeldSites(); len(held) != 0 {
		t.Errorf("HeldSites = %+v right after it is ready", held)
	}
	w.node.heldRound()
	if n := marks(); n != 2 || strings.Count(w.logs.String(), "no longer held back") != 2 {
		t.Errorf("%d marks, want 2\n%s", n, w.logs.String())
	}
}

// A node may know nothing of a site for many reasons. Only one of them is that
// it was deleted, and what belonged to the site is removed for that one only.
func TestASiteIsGoneOnlyWhenThisNodeKnows(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	here, gone := mysqlSite(t, w.dir), ids.New()
	is := func(n *Node, site string, want bool, when string) {
		t.Helper()
		if got, err := n.SiteGone(site); got != want || err != nil {
			t.Errorf("%s: gone %v, %v; want %v", when, got, err, want)
		}
	}
	is(w.node, here, false, "on the writer, a site it has")
	is(w.node, gone, true, "on the writer, one it does not have")
	if got, err := w.node.SiteGone("../" + gone); got || err == nil {
		t.Errorf("a bad name: %v, %v", got, err)
	}

	var p repl.Progress
	f := &Node{dir: t.TempDir(), follower: true, progress: func() repl.Progress { return p }}
	putFile(t, filepath.Join(f.dir, "sites", here, "meta.json"), "{}")
	is(f, gone, false, "on a follower that has not reconciled")
	p.Reconciled = true
	is(f, gone, true, "on a follower that has everything")
	is(f, here, false, "on a follower, a site it has")
	p.Pending = []repl.PendingUnit{{Unit: store.SiteUnit(gone)}}
	is(f, gone, false, "on a follower that has still to apply it")
	p.Pending = []repl.PendingUnit{{Unit: store.SiteUnit(here)}}
	is(f, gone, true, "on a follower with something else to apply")

	if err := os.RemoveAll(filepath.Join(w.dir, "sites")); err != nil {
		t.Fatal(err)
	}
	if got, err := w.node.SiteGone(gone); got || err == nil {
		t.Errorf("without the folder of all sites: %v, %v", got, err)
	}
}

// That this node started a database says something about the files it had as the
// writer. The ones it has once it was a follower are another node's.
func TestAFollowerForgetsWhatItStartedAsTheWriter(t *testing.T) {
	t.Parallel()
	w := newWriter(t, "node-a", Options{})
	site := mysqlSite(t, w.dir)
	if err := dbreplica.SetStarted(w.dir, site, "db"); err != nil {
		t.Fatal(err)
	}
	requireReady(t, w, site, true, "started by this writer")
	st, err := w.node.State()
	if err != nil {
		t.Fatal(err)
	}
	if err := w.node.followerStart(t.Context(), st); err != nil {
		t.Fatal(err)
	}
	if started, err := dbreplica.Started(w.dir, site, "db"); started || err != nil {
		t.Errorf("started %v, %v after a start as a follower", started, err)
	}
	requireReady(t, w, site, false, "the writer again, with nothing here")
}
