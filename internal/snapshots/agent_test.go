package snapshots

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/storetest"

	"github.com/ittrail/sitebin.io/internal/store"
)

// fakeBackup is the backup-now command in tests: a new archive, one second
// newer than the newest in dir.
func fakeBackup(dir string) int {
	newest := time.Time{}
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if fi, err := e.Info(); err == nil && fi.ModTime().After(newest) {
			newest = fi.ModTime()
		}
	}
	if d := os.Getenv("FAKE_BACKUP_SLEEP"); d != "" {
		if ms, err := time.ParseDuration(d); err == nil {
			time.Sleep(ms)
		}
	}
	at := time.Now().UTC()
	if !at.After(newest) {
		at = newest.Add(time.Second)
	}
	p := filepath.Join(dir, "hourly-now-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".tar")
	f, err := os.Create(p)
	if err != nil {
		return 1
	}
	tw := tar.NewWriter(f)
	body := []byte("now")
	tw.WriteHeader(&tar.Header{Name: "sites/" + siteA + "/meta.json", Typeflag: tar.TypeReg, Mode: 0o644, Size: 2, ModTime: at})
	tw.Write([]byte("{}"))
	tw.WriteHeader(&tar.Header{Name: "sites/" + siteA + "/files/now.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body)), ModTime: at})
	tw.Write(body)
	tw.Close()
	f.Close()
	os.Chtimes(p, at, at)
	return 0
}

// extractForTest is a minimal Extract: regular files and folders.
func extractForTest(dst string, r io.Reader) ([]string, error) {
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		p := filepath.Join(dst, filepath.FromSlash(entryName(h)))
		switch h.Typeflag {
		case tar.TypeDir:
			os.MkdirAll(p, 0o755)
		case tar.TypeReg:
			os.MkdirAll(filepath.Dir(p), 0o755)
			b, _ := io.ReadAll(tr)
			if err := os.WriteFile(p, b, 0o644); err != nil {
				return nil, err
			}
		}
	}
}

type fakeDocker struct {
	mu        sync.Mutex
	calls     []string
	nodes     []string // whose containers were removed, call by call
	health    func() string
	removeErr error
	// onCall, when set, runs after each call is noted: what the instance
	// does until that call.
	onCall func(call string)
}

func (d *fakeDocker) note(s string) {
	d.mu.Lock()
	d.calls = append(d.calls, s)
	hook := d.onCall
	d.mu.Unlock()
	if hook != nil {
		hook(s)
	}
}
func (d *fakeDocker) Stop(_ context.Context, n string) error  { d.note("stop " + n); return nil }
func (d *fakeDocker) Start(_ context.Context, n string) error { d.note("start " + n); return nil }
func (d *fakeDocker) Health(context.Context, string) (string, error) {
	return d.health(), nil
}
func (d *fakeDocker) RemoveManaged(_ context.Context, node string) (int, error) {
	d.mu.Lock()
	d.nodes = append(d.nodes, node)
	d.mu.Unlock()
	d.note("remove-managed")
	return 2, d.removeErr
}
func (d *fakeDocker) Calls() string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return strings.Join(d.calls, ", ")
}

type agentFixture struct {
	a      *Agent
	srv    *httptest.Server
	base   string
	data   string
	docker *fakeDocker
}

func newAgentFixture(t *testing.T, health string) *agentFixture {
	t.Helper()
	src, _ := dirFixture(t)
	base := t.TempDir()
	data := filepath.Join(base, "data")
	os.MkdirAll(filepath.Join(data, "sites"), 0o755)
	os.WriteFile(filepath.Join(data, "old.txt"), []byte("before"), 0o644)
	d := &fakeDocker{health: func() string { return health }}
	a := NewAgent(AgentConfig{
		Source: src, SourceID: "dir", StateDir: filepath.Join(base, "state"), DataDir: data,
		BackupNow: []string{os.Args[0]}, Container: "sitebin", Docker: d, Extract: extractForTest,
		HealthWait: 300 * time.Millisecond, Log: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	srv := httptest.NewServer(a.Handler())
	t.Cleanup(srv.Close)
	t.Setenv("FAKE_BACKUP_DIR", src.Dir)
	a.IndexNow(context.Background())
	return &agentFixture{a: a, srv: srv, base: base, data: data, docker: d}
}

func (f *agentFixture) get(t *testing.T, path string, v any) int {
	t.Helper()
	res, err := http.Get(f.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if v != nil {
		json.NewDecoder(res.Body).Decode(v)
	}
	return res.StatusCode
}

func (f *agentFixture) post(t *testing.T, path, body string) (int, map[string]any) {
	t.Helper()
	res, err := http.Post(f.srv.URL+path, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	var m map[string]any
	json.NewDecoder(res.Body).Decode(&m)
	return res.StatusCode, m
}

// A backup run can count as done that holds a site without its repository or
// its files, so the status names those sites.
func TestAgentStatusNamesTheSitesABackupLacksPartsOf(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	var status struct {
		LastBackup *store.BackupMark `json:"last_backup"`
	}
	if code := f.get(t, "/v1/status", &status); code != 200 || status.LastBackup != nil {
		t.Errorf("before any backup: %d %+v", code, status.LastBackup)
	}
	at := time.Date(2026, 12, 20, 3, 20, 0, 0, time.UTC)
	mark := store.BackupMark{At: at, Entries: 3, Skipped: 1, NoRepository: []store.BackupGap{{Site: "abc", Why: "it changed", Since: at}},
		NoFiles: []store.BackupGap{{Site: "xyz", Why: "they could not be read", Since: at}}}
	if err := store.WriteBackupMark(f.data, mark); err != nil {
		t.Fatal(err)
	}
	if code := f.get(t, "/v1/status", &status); code != 200 || !reflect.DeepEqual(status.LastBackup, &mark) {
		t.Errorf("status %d %+v, want %+v", code, status.LastBackup, mark)
	}
}

func TestAgentListsSnapshotsAndASitesVersions(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	var rows []snapshotRow
	if code := f.get(t, "/v1/snapshots", &rows); code != 200 || len(rows) != 2 || !rows[0].Indexed || rows[0].Sites != 2 {
		t.Fatalf("snapshots %d %+v", code, rows)
	}
	var vs struct {
		Versions []Version `json:"versions"`
		Pending  int       `json:"pending"`
	}
	if code := f.get(t, "/v1/sites/"+siteA+"/versions", &vs); code != 200 || len(vs.Versions) != 2 || vs.Pending != 0 {
		t.Fatalf("versions %d %+v", code, vs)
	}
	if vs.Versions[0].Snapshot != "sitebin-2026-11-07" || vs.Versions[1].Files != 1 {
		t.Errorf("versions = %+v", vs.Versions)
	}
	if code := f.get(t, "/v1/sites/../versions", nil); code == 200 {
		t.Error("a path that is no site id was answered")
	}
	if code := f.get(t, "/v1/sites/NOTANID/versions", nil); code != 400 {
		t.Errorf("bad id: %d", code)
	}
}

func TestAgentAnswersASitesMetaAndFiles(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	res, err := http.Get(f.srv.URL + "/v1/snapshots/sitebin-2026-11-07/sites/" + siteA + "/meta")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || string(b) != `{"mode":"viewer"}` {
		t.Fatalf("meta %d %q", res.StatusCode, b)
	}
	if code := f.get(t, "/v1/snapshots/nope/sites/"+siteA+"/meta", nil); code != 404 {
		t.Errorf("unknown snapshot: %d", code)
	}
	if code := f.get(t, "/v1/snapshots/sitebin-2026-11-07/sites/"+siteB+"x/meta", nil); code != 400 {
		t.Errorf("bad site id: %d", code)
	}
	res, _ = http.Get(f.srv.URL + "/v1/snapshots/sitebin-2026-11-07/sites/" + siteA + "/files")
	b, _ = io.ReadAll(res.Body)
	res.Body.Close()
	tr := tar.NewReader(bytes.NewReader(b))
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if strings.Join(names, ",") != "sites/"+siteA+"/files/_raw/doc.md,sites/"+siteA+"/files/index.html" {
		t.Fatalf("files tar = %v", names)
	}
}

func TestAgentAnswersASitesDatabases(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	at := time.Date(2026, 11, 8, 3, 20, 0, 0, time.UTC)
	p := filepath.Join(f.a.cfg.Source.(*DirSource).Dir, "sitebin-2026-11-08.tar")
	writeArchive(t, p, false, []entry{
		{name: "db-dumps/" + siteA + "/db.mysql.sql", body: "dump", mtime: at},
		{name: "db-dumps/" + siteA + "/old.mysql.none-timeout", mtime: at},
		{name: "db-dumps/" + siteA + "/off.mysql.none-stopped", mtime: at},
		{name: "db-dumps/" + siteB + "/db.mysql.none-too-slow", mtime: at},
		{name: "db-dumps/" + siteA + "/empty.mysql.sql", mtime: at},
		{name: "sites/" + siteA + "/meta.json", body: `{}`, mtime: at},
		{name: "sites/" + siteA + "/files/data/ibdata1", body: "hot", mtime: at},
		{name: "sites/" + siteB + "/meta.json", body: `{}`, mtime: at},
	})
	os.Chtimes(p, at, at)
	var log bytes.Buffer
	f.a.cfg.Log = slog.New(slog.NewTextHandler(&log, nil))
	f.a.IndexNow(context.Background())

	var rows []snapshotRow
	f.get(t, "/v1/snapshots?fresh=1", &rows)
	if len(rows) != 3 || rows[0].Dumped != 1 || rows[0].FilesOnly != 3 || rows[1].Dumped+rows[1].FilesOnly != 0 {
		t.Errorf("snapshots = %+v", rows)
	}
	// Which they are, and why: for the operator's list, and once in the log.
	want := []databaseRow{{siteA, "empty", "mysql", "incomplete"}, {siteA, "old", "mysql", "timeout"}, {siteB, "db", "mysql", "too-slow"}}
	if !slices.Equal(rows[0].WithoutCopy, want) || rows[1].WithoutCopy != nil {
		t.Errorf("without a consistent copy: %+v, want %+v", rows[0].WithoutCopy, want)
	}
	f.a.IndexNow(context.Background())
	if l := log.String(); strings.Count(l, "without a consistent copy") != 1 || !strings.Contains(l, siteB+"/db: too-slow") || strings.Contains(l, "/off") {
		t.Errorf("the log says\n%s", l)
	}

	c := NewClientURL(f.srv.URL, http.DefaultClient)
	body, err := c.Databases(context.Background(), "sitebin-2026-11-08", siteA)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	tr := tar.NewReader(body)
	var names []string
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		names = append(names, h.Name)
	}
	if len(names) != 4 || !slices.Contains(names, "db-dumps/"+siteA+"/db.mysql.sql") {
		t.Errorf("databases tar = %v", names)
	}
	// Markers alone, or a snapshot from before there were dumps: nothing.
	for _, x := range [][2]string{{"sitebin-2026-11-08", siteB}, {"sitebin-2026-11-07", siteA}, {"nope", siteA}} {
		if _, err := c.Databases(context.Background(), x[0], x[1]); !errors.Is(err, ErrNotFound) {
			t.Errorf("%v: %v", x, err)
		}
	}
}

func TestAgentBackupNowAnswersTheNewSnapshotIndexed(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	code, m := f.post(t, "/v1/backup-now", "")
	if code != 200 || !strings.HasPrefix(m["id"].(string), "hourly-now") || m["kind"] != "hourly" {
		t.Fatalf("backup-now %d %v", code, m)
	}
	if _, ok := f.a.idx.Get(m["id"].(string)); !ok {
		t.Error("the new snapshot was not indexed at once")
	}
	t.Setenv("FAKE_BACKUP_FAIL", "1")
	if code, _ := f.post(t, "/v1/backup-now", ""); code != 502 {
		t.Errorf("a failing backup command answered %d", code)
	}
}

func waitRestore(t *testing.T, a *Agent) RestoreState {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if s := a.restoreState(); !s.running() {
			return s
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the restore did not end")
	return RestoreState{}
}

func TestInstanceRestoreSwapsTheDataAndKeepsTheOldAsACopy(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	code, m := f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`)
	if code != 202 || m["state"] != "preparing" {
		t.Fatalf("restore %d %v", code, m)
	}
	st := waitRestore(t, f.a)
	if st.State != "done" || !strings.HasPrefix(st.Previous, "data.before-restore-") {
		t.Fatalf("state = %+v", st)
	}
	if got := f.docker.Calls(); got != "stop sitebin, remove-managed, start sitebin" {
		t.Errorf("docker calls = %q", got)
	}
	if b, err := os.ReadFile(filepath.Join(f.data, "sites", siteA, "files", "index.html")); err != nil || string(b) != "old" {
		t.Fatalf("restored data: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(f.data, "old.txt")); err == nil {
		t.Error("the data from before is still in place")
	}
	if b, _ := os.ReadFile(filepath.Join(f.base, st.Previous, "old.txt")); string(b) != "before" {
		t.Error("the data from before was not kept")
	}
	var copies []Copy
	f.get(t, "/v1/instance/copies", &copies)
	if len(copies) != 1 || copies[0].Kind != "before-restore" {
		t.Fatalf("copies = %+v", copies)
	}
	// the state survives the agent
	if again := NewAgent(f.a.cfg).restoreState(); again.State != "done" {
		t.Errorf("state after a restart of the agent = %+v", again)
	}

	// switching back to the copy is a restore too
	code, _ = f.post(t, "/v1/instance/restore", `{"copy":"`+copies[0].Name+`"}`)
	if code != 202 {
		t.Fatalf("switch back %d", code)
	}
	st = waitRestore(t, f.a)
	if st.State != "done" {
		t.Fatalf("switch back state = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(f.data, "old.txt")); string(b) != "before" {
		t.Error("switching back did not bring the old data")
	}
	f.get(t, "/v1/instance/copies", &copies)
	if len(copies) != 1 || copies[0].Name == st.Copy {
		t.Fatalf("after switching back, copies = %+v (the restored tree must be the copy now)", copies)
	}
	if code, _ := f.post(t, "/v1/instance/restore", `{"copy":"../../etc"}`); code != 404 {
		t.Errorf("a copy that is not one: %d", code)
	}
	req, _ := http.NewRequest("DELETE", f.srv.URL+"/v1/instance/copies/"+copies[0].Name, nil)
	res, _ := http.DefaultClient.Do(req)
	res.Body.Close()
	if res.StatusCode != 200 {
		t.Fatalf("delete copy %d", res.StatusCode)
	}
	f.get(t, "/v1/instance/copies", &copies)
	if len(copies) != 0 {
		t.Errorf("copies after delete = %+v", copies)
	}
}

// What the operator has to look at after a restore is in its result, which
// the admin console shows: nobody reads the agent's log after a restore that
// went well.
func TestInstanceRestoreShowsTheWarnings(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	warnings := []string{"sites/abc may still hold links."}
	f.a.cfg.Extract = func(dst string, r io.Reader) ([]string, error) {
		_, err := extractForTest(dst, r)
		return warnings, err
	}
	restore := func() RestoreState {
		t.Helper()
		if code, m := f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`); code != 202 {
			t.Fatalf("restore %d %v", code, m)
		}
		st := waitRestore(t, f.a)
		if st.State != "done" {
			t.Fatalf("state = %+v", st)
		}
		return st
	}
	if st := restore(); !strings.HasSuffix(st.Message, " for 30 days. "+warnings[0]) {
		t.Errorf("the result is %q, want the warning at its end", st.Message)
	}
	// A great many are not all written out.
	warnings = slices.Repeat(warnings, 1000)
	if st := restore(); len(st.Message) > 1000 || !strings.Contains(st.Message, "agent's log") {
		t.Errorf("the result has %d bytes: %.1000q", len(st.Message), st.Message)
	}
}

func TestInstanceRestoreSwitchesBackWhenNotHealthy(t *testing.T) {
	f := newAgentFixture(t, "unhealthy")
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-07"}`)
	st := waitRestore(t, f.a)
	if st.State != "failed" {
		// unhealthy after switching back too: failed, with the old data in place
		t.Logf("state = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(f.data, "old.txt")); string(b) != "before" {
		t.Fatal("the previous data is not back in place")
	}
	var copies []Copy
	f.get(t, "/v1/instance/copies", &copies)
	if len(copies) != 1 || copies[0].Kind != "failed-restore" {
		t.Fatalf("copies = %+v", copies)
	}

	// healthy again after switching back: rolled-back
	f2 := newAgentFixture(t, "")
	n := 0
	f2.docker.health = func() string {
		n++
		if strings.Count(f2.docker.Calls(), "start") >= 2 {
			return "healthy"
		}
		return "unhealthy"
	}
	f2.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-07"}`)
	if st := waitRestore(t, f2.a); st.State != "rolled-back" || !strings.Contains(st.Message, "failed-restore") {
		t.Fatalf("state = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(f2.data, "old.txt")); string(b) != "before" {
		t.Fatal("rolled back, but the previous data is not in place")
	}
}

func TestInstanceRestoreRefusesWithoutSpaceAndChangesNothing(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	old := diskFree
	diskFree = func(string) (uint64, error) { return 1 << 20, nil }
	defer func() { diskFree = old }()
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-07"}`)
	st := waitRestore(t, f.a)
	if st.State != "failed" || !strings.Contains(st.Message, "Not enough space") {
		t.Fatalf("state = %+v", st)
	}
	if f.docker.Calls() != "" {
		t.Errorf("docker was asked: %s", f.docker.Calls())
	}
	if code, _ := f.post(t, "/v1/instance/restore", `{}`); code != 400 {
		t.Errorf("empty body: %d", code)
	}
	if code, _ := f.post(t, "/v1/instance/restore", `{"snapshot":"nope"}`); code != 404 {
		t.Errorf("unknown snapshot: %d", code)
	}
}

// hollowSource is a source whose snapshots hold four more files of one site,
// of a size only a hole can have.
type hollowSource struct{ Source }

func (h hollowSource) Walk(ctx context.Context, id, prefix string, fn func(Item) error) error {
	for _, n := range []string{"a", "b", "c", "d"} {
		if err := fn(Item{Path: "sites/hollow/files/" + n, Size: 1 << 62, Regular: true}); err != nil {
			return err
		}
	}
	return h.Source.Walk(ctx, id, prefix, fn)
}

// The sizes a snapshot's files say they have are added up as they are, also
// past what a number holds, and the operator learns which site it is about.
func TestInstanceRestoreNamesTheSiteThatTakesTheSpace(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	f.a.cfg.Source = hollowSource{f.a.cfg.Source}
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-07"}`)
	st := waitRestore(t, f.a)
	if st.State != "failed" || !strings.Contains(st.Message, "Not enough space") || !strings.Contains(st.Message, "sites/hollow with") {
		t.Fatalf("state = %+v", st)
	}
	if f.docker.Calls() != "" {
		t.Errorf("docker was asked: %s", f.docker.Calls())
	}
}

func TestCopiesAreRemovedAfterThirtyDays(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.a.cfg.Now = func() time.Time { return now }
	old := "data.before-restore-" + now.Add(-31*24*time.Hour).Format(stampLayout)
	young := "data.failed-restore-" + now.Add(-29*24*time.Hour).Format(stampLayout)
	staging := "data.restore-" + now.Add(-2*24*time.Hour).Format(stampLayout)
	for _, d := range []string{old, young, staging} {
		os.MkdirAll(filepath.Join(f.base, d), 0o755)
	}
	f.a.pruneCopies()
	for d, want := range map[string]bool{old: false, young: true, staging: false} {
		_, err := os.Stat(filepath.Join(f.base, d))
		if got := err == nil; got != want {
			t.Errorf("%s kept = %v, want %v", d, got, want)
		}
	}
}

// A copy that is kept for 30 days keeps the analytics salts no longer than the
// data folder itself does.
func TestCopiesLoseTheirExpiredSalts(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.a.cfg.Now = func() time.Time { return now }
	name := "data.before-restore-" + now.Add(-3*24*time.Hour).Format(stampLayout)
	salts := filepath.Join(f.base, name, "analytics", "salts")
	if err := os.MkdirAll(salts, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"2026-12-07", "2026-12-08", "2026-12-09", "2026-12-10"} {
		if err := os.WriteFile(filepath.Join(salts, d), []byte(strings.Repeat("s", 32)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.a.pruneCopies()
	entries, err := os.ReadDir(salts)
	if err != nil || len(entries) != 2 || entries[0].Name() != "2026-12-09" {
		t.Errorf("the copy holds %v, %v; want the salts of the last two days", entries, err)
	}
}

// An agent that stopped mid-restore puts things right when it starts again:
// whatever the point it stopped at, the instance runs on whole data.
func TestRecoverAfterAnInterruptedRestore(t *testing.T) {
	setup := func(t *testing.T, state string, prepare func(dir string)) (*Agent, *fakeDocker, string) {
		base := t.TempDir()
		data := filepath.Join(base, "data")
		os.MkdirAll(data, 0o755)
		os.WriteFile(filepath.Join(data, "live.txt"), []byte("live"), 0o644)
		prepare(base)
		st := `{"state":"` + state + `","snapshot":"x","incoming":"data.restore-20261107T100000Z","previous":"data.before-restore-20261107T100000Z","incoming_origin":"2026-10-20T03:20:00Z"}`
		os.MkdirAll(filepath.Join(base, "state"), 0o700)
		os.WriteFile(filepath.Join(base, "state", "restore.json"), []byte(st), 0o600)
		d := &fakeDocker{health: func() string { return "healthy" }}
		a := NewAgent(AgentConfig{StateDir: filepath.Join(base, "state"), DataDir: data, Container: "sitebin", Docker: d,
			Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		a.Recover(context.Background())
		return a, d, base
	}
	read := func(p string) string { b, _ := os.ReadFile(p); return string(b) }

	t.Run("before any swap", func(t *testing.T) {
		a, d, base := setup(t, "extracting", func(base string) { os.MkdirAll(filepath.Join(base, "data.restore-20261107T100000Z"), 0o755) })
		if st := a.restoreState(); st.State != "failed" || !strings.Contains(st.Message, "Nothing was changed") {
			t.Fatalf("state = %+v", st)
		}
		if _, err := os.Stat(filepath.Join(base, "data.restore-20261107T100000Z")); err == nil {
			t.Error("the staging tree was left")
		}
		if d.Calls() != "start sitebin" {
			t.Errorf("calls = %q", d.Calls())
		}
	})
	t.Run("between the two renames", func(t *testing.T) {
		a, d, base := setup(t, "swapping", func(base string) {
			os.Rename(filepath.Join(base, "data"), filepath.Join(base, "data.before-restore-20261107T100000Z"))
		})
		if read(filepath.Join(base, "data", "live.txt")) != "live" {
			t.Fatal("the data from before is not back in place")
		}
		if st := a.restoreState(); st.State != "failed" || !strings.Contains(st.Message, "back in place") || d.Calls() != "start sitebin" {
			t.Fatalf("state = %+v, calls %q", st, d.Calls())
		}
	})
	t.Run("both renames done, not started", func(t *testing.T) {
		a, _, base := setup(t, "swapping", func(base string) {
			os.Rename(filepath.Join(base, "data"), filepath.Join(base, "data.before-restore-20261107T100000Z"))
			os.MkdirAll(filepath.Join(base, "data"), 0o755)
			os.WriteFile(filepath.Join(base, "data", "restored.txt"), []byte("old"), 0o644)
		})
		if read(filepath.Join(base, "data", "live.txt")) != "live" {
			t.Fatal("the data from before is not back in place")
		}
		c := a.copies()
		if len(c) != 1 || c[0].Kind != "failed-restore" || !c[0].Origin.Equal(time.Date(2026, 10, 20, 3, 20, 0, 0, time.UTC)) {
			t.Fatalf("copies = %+v (the restored tree, aged by its snapshot)", c)
		}
		if st := a.restoreState(); st.State != "failed" {
			t.Fatalf("state = %+v", st)
		}
	})
	t.Run("while starting", func(t *testing.T) {
		a, d, base := setup(t, "starting", func(base string) {
			os.MkdirAll(filepath.Join(base, "data.before-restore-20261107T100000Z"), 0o755)
		})
		if read(filepath.Join(base, "data", "live.txt")) != "live" || d.Calls() != "start sitebin" {
			t.Fatalf("the restored data must stay and start: calls %q", d.Calls())
		}
		if st := a.restoreState(); st.State != "failed" || !strings.Contains(st.Message, "runs on the restored data") {
			t.Fatalf("state = %+v", st)
		}
	})
}

// A copy is deleted 30 days after its CONTENTS: a restored tree that did
// not come up holds the snapshot's data, however recently it was set aside.
func TestCopiesAgeByTheirContents(t *testing.T) {
	f := newAgentFixture(t, "unhealthy")
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`)
	waitRestore(t, f.a)
	c := f.a.copies()
	if len(c) != 1 || c[0].Kind != "failed-restore" {
		t.Fatalf("copies = %+v", c)
	}
	snapAt := time.Date(2026, 11, 6, 3, 20, 0, 0, time.UTC)
	if !c[0].Origin.Equal(snapAt) {
		t.Fatalf("origin = %v, want the snapshot's %v", c[0].Origin, snapAt)
	}
	f.a.cfg.Now = func() time.Time { return snapAt.Add(30*24*time.Hour + time.Hour) }
	f.a.pruneCopies()
	if len(f.a.copies()) != 0 {
		t.Error("a copy of 30-day-old contents was kept")
	}
}

// paddedSource is a source whose Tar pads its tar like Borg's export-tar
// (Python's tarfile fills the stream to a 10240-byte record after the end
// marker) and fails when the reader stops before the padding, as exec does.
type paddedSource struct{ *DirSource }

func (p paddedSource) Tar(ctx context.Context, id string, paths []string, w io.Writer) error {
	var buf bytes.Buffer
	if err := p.DirSource.Tar(ctx, id, paths, &buf); err != nil {
		return err
	}
	buf.Write(make([]byte, 10240*3))
	_, err := io.Copy(w, &buf)
	return err
}

func TestInstanceRestoreReadsAPaddedTar(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	f.a.cfg.Source = paddedSource{f.a.cfg.Source.(*DirSource)}
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`)
	if st := waitRestore(t, f.a); st.State != "done" {
		t.Fatalf("a tar padded after its end marker failed the restore: %+v", st)
	}
}

// The space a restore needs is the whole snapshot's: Git repositories,
// accounts and analytics too, not only the sites' files the index sums.
func TestInstanceRestoreCountsTheWholeSnapshotForSpace(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	old := diskFree
	// the 07 archive: 10 bytes of site files, 36 bytes in all
	diskFree = func(string) (uint64, error) { return restoreHeadroom + 20, nil }
	defer func() { diskFree = old }()
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-07"}`)
	if st := waitRestore(t, f.a); st.State != "failed" || !strings.Contains(st.Message, "Not enough space") {
		t.Fatalf("state = %+v", st)
	}
}

// Site containers that could not be removed would keep their mounts into
// the old tree after a swap: the restore stops there and changes nothing.
func TestInstanceRestoreStopsWhenTheSiteContainersCannotBeRemoved(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	f.docker.removeErr = errors.New("container in use")
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`)
	st := waitRestore(t, f.a)
	if st.State != "failed" || !strings.Contains(st.Message, "Nothing was changed") {
		t.Fatalf("state = %+v", st)
	}
	if b, _ := os.ReadFile(filepath.Join(f.data, "old.txt")); string(b) != "before" {
		t.Fatal("the data was swapped although site containers survived")
	}
	if got := f.docker.Calls(); got != "stop sitebin, remove-managed, remove-managed, remove-managed, start sitebin" {
		t.Errorf("docker calls = %q (three tries, then the instance must run again)", got)
	}
	if c := f.a.copies(); len(c) != 0 {
		t.Errorf("copies = %+v", c)
	}
}

// A cluster's node removes its own containers alone, also when it switches back; a
// single instance knows no node. When a node cannot tell which it is, it removes
// nothing and swaps nothing.
func TestInstanceRestoreRemovesTheContainersOfThisNode(t *testing.T) {
	for name, c := range map[string]struct {
		identity, health string
		state            string
		want             []string
	}{
		"a node":                        {`{"node_id":"node1"}`, "healthy", "done", []string{"node1"}},
		"a node that switches back":     {`{"node_id":"node1"}`, "unhealthy", "failed", []string{"node1", "node1"}},
		"a single instance":             {"", "healthy", "done", []string{""}},
		"a node that is not known":      {`{"node_id":`, "healthy", "failed", nil},
		"a node with an empty identity": {`{}`, "healthy", "failed", nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := newAgentFixture(t, c.health)
			if c.identity != "" {
				if err := errors.Join(os.MkdirAll(filepath.Join(f.data, "cluster", "node"), 0o700),
					os.WriteFile(filepath.Join(f.data, "cluster", "node", "node.json"), []byte(c.identity), 0o600)); err != nil {
					t.Fatal(err)
				}
			}
			f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`)
			if st := waitRestore(t, f.a); st.State != c.state {
				t.Fatalf("state = %+v", st)
			}
			if !slices.Equal(f.docker.nodes, c.want) {
				t.Errorf("the containers removed of %q, want %q", f.docker.nodes, c.want)
			}
			if c.state == "failed" {
				if b, _ := os.ReadFile(filepath.Join(f.data, "old.txt")); string(b) != "before" {
					t.Error("the data was swapped")
				}
			}
		})
	}
}

// Restores waiting behind one backup run share the next one: each gets a
// snapshot taken after it asked, without a run each.
func TestBackupNowSharesARunAmongWaiters(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	t.Setenv("FAKE_BACKUP_SLEEP", "400ms")
	var wg sync.WaitGroup
	ids := make([]string, 4)
	for i := range ids {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			time.Sleep(time.Duration(i) * 50 * time.Millisecond)
			_, m := f.post(t, "/v1/backup-now", "")
			ids[i], _ = m["id"].(string)
		}(i)
	}
	wg.Wait()
	runs := 0
	entries, _ := os.ReadDir(f.a.cfg.Source.(*DirSource).Dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "hourly-now-") {
			runs++
		}
	}
	if runs != 2 {
		t.Errorf("%d backup runs for 4 requests arriving during the first, want 2 (ids %v)", runs, ids)
	}
	for i, id := range ids {
		if id == "" {
			t.Errorf("request %d got no snapshot", i)
		}
	}
}

// clusterT0 is the time every file of memberCluster carries, so that a copy
// which does not keep the times shows.
var clusterT0 = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

// memberFiles are the regular files of memberCluster's cluster folder.
var memberFiles = map[string]string{
	"cluster/cluster.json":                `{"cluster_id":"live","epoch":4}`,
	"cluster/id":                          "live-id\n",
	"cluster/ca/ca.key":                   "live CA key",
	"cluster/ca/ca.crt":                   "live CA cert",
	"cluster/node/node.key":               "live node key",
	"cluster/node/peers.json":             `{"peers":"live"}`,
	"cluster/node/journal/00000001.seg":   "records",
	"cluster/node/staging/abc/plan.json":  "a staged apply",
	"cluster/inbox/n":                     "a change note",
	"cluster/lock":                        "",
	setAside + "files/big":                strings.Repeat("a large file of a set-aside site ", 300),
	setAside + "node_modules/tool/cli.js": "#!/usr/bin/env node",
}

// setAside is a set-aside container site in memberCluster: what a
// divergence keeps under cluster/diverged/.
const setAside = "cluster/diverged/e1-20261101/units/s1/"

// memberLinks are memberCluster's links below the set-aside (unix only:
// symlinks need elevation on Windows), by their targets: a relative one, an
// absolute one and one that names nothing.
func memberLinks(data string) map[string]string {
	return map[string]string{
		setAside + "node_modules/.bin/tool": "../tool/cli.js",
		setAside + "files/abs":              filepath.Join(data, "sites"),
		setAside + "files/gone":             "no-such-file",
	}
}

// memberPair is the hard-linked pair below the set-aside: files/big and
// this second name of it.
const memberPair = setAside + "files/big.hardlink"

// memberCluster writes a member's cluster folder into data: the files of
// memberFiles, memberPair as a hard link of files/big, and on unix the links
// of memberLinks. Every entry but the links is dated clusterT0, the folders
// too, and modes vary (ca/ is 0750, ca/ca.crt 0640), so that a copy which
// does not keep them shows.
func memberCluster(t *testing.T, data string) {
	t.Helper()
	for p, body := range memberFiles {
		full := filepath.Join(data, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(data, filepath.FromSlash(setAside+"files/big")), filepath.Join(data, filepath.FromSlash(memberPair))); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		for p, target := range memberLinks(data) {
			full := filepath.Join(data, filepath.FromSlash(p))
			if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(target, full); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.Chmod(filepath.Join(data, "cluster", "ca", "ca.crt"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(data, "cluster", "ca"), 0o750); err != nil {
		t.Fatal(err)
	}
	// The times last, the deepest first, so that no write moves a folder's.
	var all []string
	if err := filepath.WalkDir(filepath.Join(data, "cluster"), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type()&fs.ModeSymlink == 0 {
			all = append(all, p)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for i := len(all) - 1; i >= 0; i-- {
		if err := os.Chtimes(all[i], clusterT0, clusterT0); err != nil {
			t.Fatal(err)
		}
	}
}

// memberCarryBytes is what a carry of memberCluster copies: its files but
// the journal and staging area, the hard-linked pair once where a carry
// keeps it one (unix; elsewhere each name is copied whole).
func memberCarryBytes() int64 {
	var n int64
	for p, body := range memberFiles {
		if strings.HasPrefix(p, "cluster/node/journal/") || strings.HasPrefix(p, "cluster/node/staging/") {
			continue
		}
		n += int64(len(body))
	}
	if runtime.GOOS == "windows" {
		n += int64(len(memberFiles[setAside+"files/big"]))
	}
	return n
}

// memberSnapshot adds sitebin-2026-11-08 to the fixture's snapshots: an
// archive of another member, with a site and that member's cluster files.
func (f *agentFixture) memberSnapshot(t *testing.T) {
	t.Helper()
	at := time.Date(2026, 11, 8, 3, 20, 0, 0, time.UTC)
	p := filepath.Join(f.a.cfg.Source.(*DirSource).Dir, "sitebin-2026-11-08.tar")
	writeArchive(t, p, false, []entry{
		{name: "sites/" + siteA + "/meta.json", body: `{"mode":"webserver"}`, mtime: at},
		{name: "sites/" + siteA + "/files/index.html", body: "member", mtime: at},
		{name: "cluster/cluster.json", body: `{"cluster_id":"other","epoch":9}`, mtime: at},
		{name: "cluster/id", body: "other-id\n", mtime: at},
		{name: "cluster/node/node.key", body: "other node key", mtime: at},
	})
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

// withoutJournal is a recorded cluster folder without the node's journal
// and staging area, which a restore leaves behind.
func withoutJournal(s storetest.Snapshot) storetest.Snapshot {
	out := storetest.Snapshot{}
	for p, n := range s {
		if p == "node/journal" || strings.HasPrefix(p, "node/journal/") || p == "node/staging" || strings.HasPrefix(p, "node/staging/") {
			continue
		}
		out[p] = n
	}
	return out
}

// noRestoredFile skips the restore marker in a recorded cluster folder.
func noRestoredFile(rel string, _ bool) bool { return rel == "restored" }

// The instance restore of a member keeps the node's cluster folder: copied
// from the live data after the instance stopped and its containers were
// removed (until then it keeps changing), without the journal and staging
// area, and marked restored. The data from before keeps its own.
func TestInstanceRestoreCarriesTheLiveClusterFolder(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	memberCluster(t, f.data)
	f.memberSnapshot(t)
	// What the instance writes until it is stopped and its containers are
	// gone: a copy made any earlier would miss it.
	peers := filepath.Join(f.data, "cluster", "node", "peers.json")
	f.docker.onCall = func(call string) {
		if call == "remove-managed" {
			os.WriteFile(peers, []byte(`{"peers":"at the removal"}`), 0o600)
			os.Chtimes(peers, clusterT0, clusterT0)
		}
	}
	if code, m := f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-08"}`); code != 202 {
		t.Fatalf("restore %d %v", code, m)
	}
	st := waitRestore(t, f.a)
	if st.State != "done" {
		t.Fatalf("state = %+v", st)
	}
	if got := f.docker.Calls(); got != "stop sitebin, remove-managed, start sitebin" {
		t.Errorf("docker calls = %q", got)
	}
	previous := filepath.Join(f.base, st.Previous, "cluster")
	kept := storetest.Take(t, previous, storetest.Options{})
	got := storetest.Take(t, filepath.Join(f.data, "cluster"), storetest.Options{Skip: noRestoredFile})
	if diff := storetest.Diff(withoutJournal(kept), got); len(diff) > 0 {
		t.Fatalf("the restored data's cluster folder is not the live one:\n%s", strings.Join(diff, "\n"))
	}
	if b, _ := os.ReadFile(peers); string(b) != `{"peers":"at the removal"}` {
		t.Errorf("peers.json = %q: the copy was made before the containers were removed", b)
	}
	if b, _ := os.ReadFile(filepath.Join(f.data, "cluster", "id")); string(b) != "live-id\n" {
		t.Errorf("cluster/id = %q, want the node's own", b)
	}
	for _, gone := range []string{"node/journal", "node/staging"} {
		if _, err := os.Lstat(filepath.Join(f.data, "cluster", filepath.FromSlash(gone))); !os.IsNotExist(err) {
			t.Errorf("cluster/%s was carried over: %v", gone, err)
		}
	}
	b, err := os.ReadFile(filepath.Join(f.data, "cluster", "restored"))
	if at, perr := time.Parse(time.RFC3339, strings.TrimSpace(string(b))); err != nil || perr != nil || time.Since(at) > time.Minute || !strings.HasSuffix(strings.TrimSpace(string(b)), "Z") {
		t.Errorf("restored marker = %q, %v, %v", b, err, perr)
	}
	if fi, err := os.Stat(filepath.Join(f.data, "cluster", "restored")); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600) {
		t.Errorf("restored marker: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(filepath.Join(f.data, "sites", siteA, "files", "index.html")); string(b) != "member" {
		t.Errorf("the sites are not the snapshot's: %q", b)
	}
	// The data from before still holds its own cluster folder, whole.
	for p, want := range map[string]string{
		"node/journal/00000001.seg":  "records",
		"node/staging/abc/plan.json": "a staged apply",
		"id":                         "live-id\n",
	} {
		if b, err := os.ReadFile(filepath.Join(previous, filepath.FromSlash(p))); err != nil || string(b) != want {
			t.Errorf("the kept copy's cluster/%s = %q %v", p, b, err)
		}
	}
	if _, err := os.Lstat(filepath.Join(previous, "restored")); !os.IsNotExist(err) {
		t.Errorf("the kept copy was marked restored: %v", err)
	}
	if left := leftovers(t, f.base); len(left) > 0 {
		t.Errorf("left beside the data: %v", left)
	}
}

// leftovers lists what is beside the data directory but the data, the
// agent's state and kept copies.
func leftovers(t *testing.T, base string) []string {
	t.Helper()
	ents, err := os.ReadDir(base)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		n := e.Name()
		if n != "data" && n != "state" && !strings.HasPrefix(n, "data.before-restore-") && !strings.HasPrefix(n, "data.failed-restore-") {
			out = append(out, n)
		}
	}
	return out
}

// A cluster folder that cannot be carried over stops the restore before the
// swap: the instance runs again on its data, unchanged.
func TestInstanceRestoreCarryFailureRunsAgain(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	memberCluster(t, f.data)
	// An incoming tree nothing can be written into, for root too: the
	// extraction leaves a file where the tree's folder should be.
	f.a.cfg.Extract = func(dst string, r io.Reader) ([]string, error) {
		if _, err := extractForTest(dst, r); err != nil {
			return nil, err
		}
		if err := os.RemoveAll(dst); err != nil {
			return nil, err
		}
		return nil, os.WriteFile(dst, []byte("not a folder"), 0o644)
	}
	before := storetest.Take(t, f.data, storetest.Options{})
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`)
	st := waitRestore(t, f.a)
	const pre, post = "The node's cluster folder could not be carried over: ", ". Nothing was changed; the instance runs again."
	if st.State != "failed" || !strings.HasPrefix(st.Message, pre) || !strings.HasSuffix(st.Message, post) || len(st.Message) == len(pre)+len(post) {
		t.Fatalf("state = %+v", st)
	}
	if got := f.docker.Calls(); got != "stop sitebin, remove-managed, start sitebin" {
		t.Errorf("docker calls = %q, want the instance started again", got)
	}
	if diff := storetest.Diff(before, storetest.Take(t, f.data, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("the data changed:\n%s", strings.Join(diff, "\n"))
	}
	if c := f.a.copies(); len(c) != 0 {
		t.Errorf("copies = %+v", c)
	}
	if left := leftovers(t, f.base); len(left) > 0 {
		t.Errorf("left beside the data: %v", left)
	}
}

// A single instance (no cluster state live) is restored as before cluster
// mode, but for cluster/: of it only cluster/id comes in, so that no tree —
// an older build's archive or a copy kept from before the node left —
// brings a membership back. No marker.
func TestInstanceRestoreOfASingleInstanceKeepsOnlyTheID(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	if err := os.MkdirAll(filepath.Join(f.data, "cluster"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(f.data, "cluster", "id"), []byte("live-id\n"), 0o600)
	os.WriteFile(filepath.Join(f.data, "cluster", "lock"), nil, 0o600)
	f.memberSnapshot(t)
	var extracted storetest.Snapshot
	f.a.cfg.Extract = func(dst string, r io.Reader) ([]string, error) {
		warnings, err := extractForTest(dst, r)
		extracted = storetest.Take(t, dst, storetest.Options{})
		return warnings, err
	}
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-08"}`)
	if st := waitRestore(t, f.a); st.State != "done" {
		t.Fatalf("state = %+v", st)
	}
	want := storetest.Snapshot{}
	for p, n := range extracted {
		if !strings.HasPrefix(p, "cluster/") || p == "cluster/id" {
			want[p] = n
		}
	}
	if diff := storetest.Diff(want, storetest.Take(t, f.data, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("the restored data is not the tree as extracted with only cluster/id of cluster/:\n%s", strings.Join(diff, "\n"))
	}
	if b, _ := os.ReadFile(filepath.Join(f.data, "cluster", "id")); string(b) != "other-id\n" {
		t.Errorf("cluster/id = %q, want the snapshot's", b)
	}
	if left := leftovers(t, f.base); len(left) > 0 {
		t.Errorf("left beside the data: %v", left)
	}

	// carryCluster itself: no state live, an incoming tree that holds only
	// cluster/id is not touched, and nothing is set aside for it.
	live, incoming := t.TempDir(), t.TempDir()
	os.MkdirAll(filepath.Join(live, "cluster"), 0o755)
	os.WriteFile(filepath.Join(live, "cluster", "id"), []byte("live-id\n"), 0o600)
	os.MkdirAll(filepath.Join(incoming, "cluster"), 0o755)
	os.WriteFile(filepath.Join(incoming, "cluster", "id"), []byte("incoming-id\n"), 0o600)
	pre := storetest.Take(t, incoming, storetest.Options{})
	c, err := carryCluster(live, incoming, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.work != "" {
		t.Errorf("a work folder for nothing to carry: %s", c.work)
	}
	if diff := storetest.Diff(pre, storetest.Take(t, incoming, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("carryCluster changed a single instance's incoming tree:\n%s", strings.Join(diff, "\n"))
	}
	// One that holds more keeps only its cluster/id, and an undo puts the
	// rest back.
	os.MkdirAll(filepath.Join(incoming, "cluster", "node"), 0o755)
	os.WriteFile(filepath.Join(incoming, "cluster", "node", "node.key"), []byte("an old membership"), 0o600)
	pre = storetest.Take(t, incoming, storetest.Options{})
	c, err = carryCluster(live, incoming, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, filepath.Join(incoming, "cluster")); len(got) != 1 || got["id"] != "incoming-id\n" {
		t.Errorf("the incoming cluster folder holds %v, want only its own id", got)
	}
	if err := c.undo(incoming); err != nil {
		t.Fatal(err)
	}
	if diff := storetest.Diff(pre, storetest.Take(t, incoming, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("the undo did not put the incoming tree back:\n%s", strings.Join(diff, "\n"))
	}
	if w := carryWorks(t, filepath.Dir(incoming)); len(w) > 0 {
		t.Errorf("work folders left: %v", w)
	}
}

// A node that left its cluster keeps the list of the databases that did not stay
// with it (store.ClusterNotHereDir): without it their projects would start on
// empty ones. The snapshot has no list, a kept copy may have its own.
func TestInstanceRestoreKeepsTheListOfDatabasesThatAreNotHere(t *testing.T) {
	const list = "cluster/not-here/"
	f := newAgentFixture(t, "healthy")
	writeTree(t, f.data, map[string]string{"cluster/id": "live-id\n", "cluster/lock": "", list + siteA + "/db": "", list + siteA + "/mysql data": ""})
	f.memberSnapshot(t)
	f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-08"}`)
	if st := waitRestore(t, f.a); st.State != "done" {
		t.Fatalf("state = %+v", st)
	}
	want := map[string]string{"id": "other-id\n", "not-here/" + siteA + "/db": "", "not-here/" + siteA + "/mysql data": ""}
	if got := readTree(t, filepath.Join(f.data, "cluster")); !maps.Equal(got, want) {
		t.Errorf("after a snapshot the cluster folder holds %q, want %q", got, want)
	}

	name := f.keptCopy(t, map[string]string{"id": "copy-id\n", "node/node.key": "an old membership", "not-here/" + siteA + "/db": "", "not-here/" + siteB + "/db": ""})
	f.post(t, "/v1/instance/restore", `{"copy":"`+name+`"}`)
	if st := waitRestore(t, f.a); st.State != "done" {
		t.Fatalf("state = %+v", st)
	}
	want["id"], want["not-here/"+siteB+"/db"] = "copy-id\n", ""
	if got := readTree(t, filepath.Join(f.data, "cluster")); !maps.Equal(got, want) {
		t.Errorf("after a kept copy the cluster folder holds %q, want %q", got, want)
	}
	if left := leftovers(t, f.base); len(left) > 0 {
		t.Errorf("left beside the data: %v", left)
	}
}

// Only what is an entry of the list is taken, and nothing is followed. A list
// that cannot be read stops the restore: nobody knows what it says.
func TestCarryClusterTakesOnlyEntriesOfTheList(t *testing.T) {
	const list = "cluster/not-here/"
	live, incoming := t.TempDir(), t.TempDir()
	writeTree(t, live, map[string]string{
		"cluster/id": "live-id\n", list + siteA + "/db": "", list + siteA + "/full": "text", list + siteA + "/.hidden": "",
		list + siteA + "/sub/db": "", list + "no-site/db": "", list + "file": "", "elsewhere/db": "",
	})
	links := os.Symlink(filepath.Join(live, "elsewhere"), filepath.Join(live, filepath.FromSlash(list+siteB))) == nil &&
		os.Symlink(filepath.Join(live, "elsewhere", "db"), filepath.Join(live, filepath.FromSlash(list+siteA+"/linked"))) == nil
	if !links && runtime.GOOS != "windows" {
		t.Fatal("no links")
	}
	if os.Geteuid() == 0 {
		for _, p := range []string{"cluster", "cluster/not-here", list + siteA, list + siteA + "/db"} {
			if err := os.Lchown(filepath.Join(live, filepath.FromSlash(p)), 4321, 4322); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The incoming tree has no cluster folder at all.
	c, err := carryCluster(live, incoming, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, filepath.Join(incoming, "cluster")); !maps.Equal(got, map[string]string{"not-here/" + siteA + "/db": ""}) {
		t.Errorf("the incoming cluster folder holds %q", got)
	}
	if os.Geteuid() == 0 {
		for _, p := range []string{"cluster", "cluster/not-here", list + siteA, list + siteA + "/db"} {
			fi, err := os.Lstat(filepath.Join(incoming, filepath.FromSlash(p)))
			if err != nil {
				t.Fatal(err)
			}
			if uid, gid, ok := fileOwner(fi); !ok || uid != 4321 || gid != 4322 {
				t.Errorf("%s is owned by %d:%d (%v)", p, uid, gid, ok)
			}
		}
	}
	if err := c.undo(incoming); err != nil {
		t.Fatal(err)
	}
	if got := readTree(t, incoming); len(got) != 0 {
		t.Errorf("after the undo the tree holds %q", got)
	}

	if runtime.GOOS == "windows" {
		return // a path below a file is "not there" on Windows, not an error
	}
	broken := t.TempDir()
	writeTree(t, broken, map[string]string{"cluster/id": "live-id\n", "cluster/not-here": "no folder"})
	writeTree(t, incoming, map[string]string{"cluster/id": "incoming-id\n"})
	if _, err := carryCluster(broken, incoming, nil); err == nil {
		t.Error("a list that cannot be read was passed over")
	}
	if got := readTree(t, incoming); !maps.Equal(got, map[string]string{"cluster/id": "incoming-id\n"}) {
		t.Errorf("the incoming tree was changed: %q", got)
	}
	if w := carryWorks(t, filepath.Dir(incoming)); len(w) > 0 {
		t.Errorf("work folders left: %v", w)
	}
}

// readTree answers the regular files below root by slash path, with their
// contents.
func readTree(t *testing.T, root string) map[string]string {
	t.Helper()
	out := map[string]string{}
	if err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() {
			return err
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out[filepath.ToSlash(rel)] = string(b)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return out
}

// writeTree writes files (slash paths below root, with their contents).
func writeTree(t *testing.T, root string, files map[string]string) {
	t.Helper()
	for p, body := range files {
		full := filepath.Join(root, filepath.FromSlash(p))
		if err := os.MkdirAll(filepath.Dir(full), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// carryWorks lists the carry work folders in dir.
func carryWorks(t *testing.T, dir string) []string {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, e := range ents {
		if strings.Contains(e.Name(), ".cluster-carry-") {
			out = append(out, e.Name())
		}
	}
	return out
}

// carryCluster gives the copy the live entries' owners: the agent runs as
// root, and the instance's user must own its cluster files.
func TestCarryClusterKeepsOwners(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root, as the agent runs")
	}
	live, incoming := t.TempDir(), t.TempDir()
	memberCluster(t, live)
	if err := filepath.WalkDir(filepath.Join(live, "cluster"), func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, 4321, 4322)
	}); err != nil {
		t.Fatal(err)
	}
	c, err := carryCluster(live, incoming, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.done()
	tool := strings.TrimPrefix(setAside, "cluster/") + "node_modules/.bin/tool"
	pair := strings.TrimPrefix(memberPair, "cluster/")
	for _, p := range []string{"", "node", "node/node.key", "ca/ca.key", "cluster.json", "restored", tool, pair} {
		fi, err := os.Lstat(filepath.Join(incoming, "cluster", filepath.FromSlash(p)))
		if err != nil {
			t.Fatal(err)
		}
		if uid, gid, ok := fileOwner(fi); !ok || uid != 4321 || gid != 4322 {
			t.Errorf("cluster/%s is owned by %d:%d (%v), want 4321:4322", p, uid, gid, ok)
		}
	}
}

// With a Writer that refuses (a follower, a node waiting to resume), a
// snapshot now and the instance restore answer 409 with its text, and
// nothing runs. A Writer that lets them through is asked once per request.
func TestAgentRefusesOnAFollower(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	memberCluster(t, f.data)
	follower := errors.New("not the writer: this node is a follower of cluster c1; run this on the writer, node-a")
	var mu sync.Mutex
	refusal, asked := follower, 0
	f.a.cfg.Writer = func() error {
		mu.Lock()
		defer mu.Unlock()
		asked++
		return refusal
	}
	timesAsked := func() int {
		mu.Lock()
		defer mu.Unlock()
		return asked
	}
	src := f.a.cfg.Source.(*DirSource).Dir
	archives := func() int {
		ents, _ := os.ReadDir(src)
		return len(ents)
	}
	nArchives := archives()
	before := storetest.Take(t, f.data, storetest.Options{})

	if code, m := f.post(t, "/v1/backup-now", ""); code != 409 || m["error"] != follower.Error() {
		t.Errorf("backup-now on a follower: %d %v", code, m)
	}
	if code, m := f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`); code != 409 || m["error"] != follower.Error() {
		t.Errorf("instance restore on a follower: %d %v", code, m)
	}
	if st := f.a.restoreState(); st.State != "idle" {
		t.Errorf("restore state = %+v, want never started", st)
	}
	if n := archives(); n != nArchives {
		t.Errorf("%d archives, want %d: a snapshot was taken", n, nArchives)
	}
	if got := f.docker.Calls(); got != "" {
		t.Errorf("docker was asked: %s", got)
	}
	if diff := storetest.Diff(before, storetest.Take(t, f.data, storetest.Options{})); len(diff) > 0 {
		t.Fatalf("the data changed:\n%s", strings.Join(diff, "\n"))
	}
	if n := timesAsked(); n != 2 {
		t.Errorf("Writer asked %d times, want once per request", n)
	}

	mu.Lock()
	refusal = nil
	mu.Unlock()
	if code, m := f.post(t, "/v1/backup-now", ""); code != 200 {
		t.Errorf("backup-now on the writer: %d %v", code, m)
	}
	if code, _ := f.post(t, "/v1/instance/restore", `{"snapshot":"sitebin-2026-11-06"}`); code != 202 {
		t.Errorf("instance restore on the writer: %d", code)
	}
	if st := waitRestore(t, f.a); st.State != "done" {
		t.Errorf("instance restore on the writer: state = %+v", st)
	}
	if n := timesAsked(); n != 4 {
		t.Errorf("Writer asked %d times, want once per request", n)
	}
}

// What a set-aside keeps in cluster/diverged/ comes through a carry
// as it is: links as links with the same target (never followed, a dangling
// one too), a hard-linked pair still one file (never one with the live
// tree's), and every mode and time, the folders' included.
func TestCarryClusterKeepsLinksModesTimesAndHardLinks(t *testing.T) {
	live, incoming := t.TempDir(), t.TempDir()
	memberCluster(t, live)
	c, err := carryCluster(live, incoming, nil)
	if err != nil {
		t.Fatal(err)
	}
	c.done()
	src, dst := filepath.Join(live, "cluster"), filepath.Join(incoming, "cluster")
	in := func(root, p string) string {
		return filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(p, "cluster/")))
	}
	if diff := storetest.Diff(withoutJournal(storetest.Take(t, src, storetest.Options{})), storetest.Take(t, dst, storetest.Options{Skip: noRestoredFile})); len(diff) > 0 {
		t.Fatalf("the carried folder is not the live one:\n%s", strings.Join(diff, "\n"))
	}
	if runtime.GOOS != "windows" {
		for p, target := range memberLinks(live) {
			fi, err := os.Lstat(in(dst, p))
			if err != nil || fi.Mode()&fs.ModeSymlink == 0 {
				t.Errorf("%s is not a link in the copy: %v %v", p, fi, err)
				continue
			}
			if got, err := os.Readlink(in(dst, p)); err != nil || got != target {
				t.Errorf("%s -> %q %v, want %q", p, got, err, target)
			}
		}
		for rel, want := range map[string]fs.FileMode{"ca": 0o750, "ca/ca.crt": 0o640, "node/node.key": 0o600} {
			if fi, err := os.Lstat(filepath.Join(dst, filepath.FromSlash(rel))); err != nil || fi.Mode().Perm() != want {
				t.Errorf("cluster/%s: %v %v, want mode %v", rel, fi, err, want)
			}
		}
	}
	for _, rel := range []string{"ca", "node", "diverged/e1-20261101/units/s1/files"} {
		if fi, err := os.Lstat(filepath.Join(dst, filepath.FromSlash(rel))); err != nil || !fi.ModTime().Equal(clusterT0) {
			t.Errorf("the folder cluster/%s: %v %v, want its time %v", rel, fi, err, clusterT0)
		}
	}
	big, pair := in(dst, setAside+"files/big"), in(dst, memberPair)
	a, errA := os.Lstat(big)
	b, errB := os.Lstat(pair)
	l, errL := os.Lstat(in(src, setAside+"files/big"))
	if errA != nil || errB != nil || errL != nil {
		t.Fatal(errA, errB, errL)
	}
	if runtime.GOOS != "windows" && !os.SameFile(a, b) {
		t.Error("the hard-linked pair was copied apart")
	}
	if got, _ := os.ReadFile(pair); string(got) != memberFiles[setAside+"files/big"] {
		t.Error("the pair's second name does not hold the file")
	}
	if os.SameFile(a, l) || os.SameFile(b, l) {
		t.Error("the copy is hard-linked to the live tree's file")
	}
}

// A carry into a tree with no cluster/ of its own puts the live one there,
// and an undo leaves that tree without one again.
func TestCarryClusterIntoATreeWithoutCluster(t *testing.T) {
	live, incoming := t.TempDir(), t.TempDir()
	memberCluster(t, live)
	os.WriteFile(filepath.Join(incoming, "old.txt"), []byte("old"), 0o600)
	c, err := carryCluster(live, incoming, nil)
	if err != nil {
		t.Fatal(err)
	}
	if diff := storetest.Diff(withoutJournal(storetest.Take(t, filepath.Join(live, "cluster"), storetest.Options{})), storetest.Take(t, filepath.Join(incoming, "cluster"), storetest.Options{Skip: noRestoredFile})); len(diff) > 0 {
		t.Fatalf("the carried folder is not the live one:\n%s", strings.Join(diff, "\n"))
	}
	if _, err := os.Lstat(filepath.Join(incoming, "cluster", "restored")); err != nil {
		t.Errorf("no restore marker: %v", err)
	}
	if err := c.undo(incoming); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(incoming, "cluster")); !os.IsNotExist(err) {
		t.Errorf("after the undo the tree holds a cluster folder: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(incoming, "old.txt")); string(b) != "old" {
		t.Errorf("old.txt = %q", b)
	}
	if w := carryWorks(t, filepath.Dir(incoming)); len(w) > 0 {
		t.Errorf("work folders left: %v", w)
	}
}

// The bytes a carry copies, which the restore's space check counts: a
// hard-linked group once where the carry keeps it one; nothing for a node
// that is no member.
func TestCarrySizeCountsAHardLinkGroupOnce(t *testing.T) {
	live := t.TempDir()
	memberCluster(t, live)
	if n, err := carrySize(live); err != nil || n != memberCarryBytes() {
		t.Errorf("carrySize = %d %v, want %d", n, err, memberCarryBytes())
	}
	single := t.TempDir()
	writeTree(t, single, map[string]string{"cluster/id": "single-id\n"})
	if n, err := carrySize(single); err != nil || n != 0 {
		t.Errorf("carrySize of a single instance = %d %v, want 0", n, err)
	}
}

// keptCopy makes a kept copy beside the fixture's data, as an earlier
// restore leaves one, holding cluster (below its cluster/) when not nil;
// it answers the copy's name.
func (f *agentFixture) keptCopy(t *testing.T, cluster map[string]string) string {
	t.Helper()
	const name = "data.before-restore-20261101T120000Z"
	files := map[string]string{"sites/" + siteA + "/files/index.html": "the copy", "copy.txt": "copy"}
	for p, body := range cluster {
		files["cluster/"+p] = body
	}
	writeTree(t, filepath.Join(f.base, name), files)
	return name
}

// copyCluster is a kept copy's own cluster folder: the same node, earlier.
var copyCluster = map[string]string{
	"cluster.json":              `{"cluster_id":"live","epoch":2}`,
	"id":                        "live-id\n",
	"node/node.key":             "live node key",
	"node/journal/00000001.seg": "older records",
	"restored":                  "2026-10-01T00:00:00Z\n",
}

// The space a restore needs counts the node's cluster folder it carries,
// for a snapshot and for a kept copy alike: one byte short refuses, with
// nothing changed; exactly enough goes ahead.
func TestInstanceRestoreCountsTheCarriedClusterFolderForSpace(t *testing.T) {
	old := diskFree
	defer func() { diskFree = old }()
	for _, kind := range []string{"snapshot", "copy"} {
		for _, short := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s short %v", kind, short), func(t *testing.T) {
				f := newAgentFixture(t, "healthy")
				memberCluster(t, f.data)
				body, need := `{"copy":"`+f.keptCopy(t, nil)+`"}`, restoreHeadroom+memberCarryBytes()
				if kind == "snapshot" {
					body = `{"snapshot":"sitebin-2026-11-07"}`
					if err := f.a.cfg.Source.Walk(context.Background(), "sitebin-2026-11-07", "", func(it Item) error {
						if it.Regular {
							need += it.Size
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				free := need
				if short {
					free--
				}
				diskFree = func(string) (uint64, error) { return uint64(free), nil }
				before := storetest.Take(t, f.data, storetest.Options{})
				f.post(t, "/v1/instance/restore", body)
				st := waitRestore(t, f.a)
				if !short {
					if st.State != "done" {
						t.Fatalf("with exactly enough space: state = %+v", st)
					}
					return
				}
				if st.State != "failed" || !strings.Contains(st.Message, "Not enough space") {
					t.Fatalf("one byte short: state = %+v", st)
				}
				if got := f.docker.Calls(); got != "" {
					t.Errorf("docker was asked: %s", got)
				}
				if diff := storetest.Diff(before, storetest.Take(t, f.data, storetest.Options{})); len(diff) > 0 {
					t.Errorf("the data changed:\n%s", strings.Join(diff, "\n"))
				}
			})
		}
	}
}

// A member restoring a kept copy keeps its own cluster folder, as with a
// snapshot, and nothing is left beside the data.
func TestInstanceRestoreOfAKeptCopyOnAMember(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	memberCluster(t, f.data)
	name := f.keptCopy(t, copyCluster)
	live := storetest.Take(t, filepath.Join(f.data, "cluster"), storetest.Options{})
	f.post(t, "/v1/instance/restore", `{"copy":"`+name+`"}`)
	if st := waitRestore(t, f.a); st.State != "done" {
		t.Fatalf("state = %+v", st)
	}
	got := storetest.Take(t, filepath.Join(f.data, "cluster"), storetest.Options{Skip: noRestoredFile})
	if diff := storetest.Diff(withoutJournal(live), got); len(diff) > 0 {
		t.Fatalf("the restored data's cluster folder is not the live one:\n%s", strings.Join(diff, "\n"))
	}
	if b, _ := os.ReadFile(filepath.Join(f.data, "cluster", "restored")); strings.HasPrefix(string(b), "2026-10-01") {
		t.Errorf("the marker is the copy's old one: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(f.data, "copy.txt")); string(b) != "copy" {
		t.Errorf("the data is not the copy's: %q", b)
	}
	if left := leftovers(t, f.base); len(left) > 0 {
		t.Errorf("left beside the data: %v", left)
	}
}

// A kept copy the restore does not keep (it did not come up, and the data
// from before is back) holds its own cluster folder again, whatever it held:
// the copy is not the restore's to change.
func TestInstanceRestoreOfAKeptCopyThatFailsKeepsItsOwnClusterFolder(t *testing.T) {
	for _, tc := range []struct {
		name    string
		cluster map[string]string
	}{{"with a cluster folder", copyCluster}, {"without one", nil}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAgentFixture(t, "")
			f.docker.health = func() string {
				if strings.Count(f.docker.Calls(), "start") >= 2 {
					return "healthy"
				}
				return "unhealthy"
			}
			memberCluster(t, f.data)
			name := f.keptCopy(t, tc.cluster)
			own := storetest.Take(t, filepath.Join(f.base, name), storetest.Options{})
			liveBefore := storetest.Take(t, f.data, storetest.Options{})
			f.post(t, "/v1/instance/restore", `{"copy":"`+name+`"}`)
			if st := waitRestore(t, f.a); st.State != "rolled-back" {
				t.Fatalf("state = %+v", st)
			}
			var failed string
			for _, c := range f.a.copies() {
				if c.Kind == "failed-restore" {
					failed = c.Name
				}
			}
			if failed == "" {
				t.Fatalf("no failed-restore copy: %+v", f.a.copies())
			}
			if diff := storetest.Diff(own, storetest.Take(t, filepath.Join(f.base, failed), storetest.Options{})); len(diff) > 0 {
				t.Fatalf("the copy is not as it was:\n%s", strings.Join(diff, "\n"))
			}
			if diff := storetest.Diff(liveBefore, storetest.Take(t, f.data, storetest.Options{})); len(diff) > 0 {
				t.Fatalf("the data from before is not back as it was:\n%s", strings.Join(diff, "\n"))
			}
			if left := leftovers(t, f.base); len(left) > 0 {
				t.Errorf("left beside the data: %v", left)
			}
		})
	}
}

// A kept copy from before the node left its cluster brings back only its
// cluster/id onto a node that is no member: never the state, the keys or
// the peers of that old membership.
func TestInstanceRestoreOfAKeptCopyOnASingleInstanceKeepsOnlyTheID(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	writeTree(t, f.data, map[string]string{"cluster/id": "live-id\n"})
	name := f.keptCopy(t, map[string]string{
		"cluster.json":    `{"cluster_id":"old","epoch":7}`,
		"id":              "copy-id\n",
		"ca/ca.key":       "the old CA key",
		"node/node.key":   "the old node key",
		"node/peers.json": `{"peers":"old"}`,
		"restored":        "2026-10-01T00:00:00Z\n",
	})
	f.post(t, "/v1/instance/restore", `{"copy":"`+name+`"}`)
	if st := waitRestore(t, f.a); st.State != "done" {
		t.Fatalf("state = %+v", st)
	}
	if got := readTree(t, filepath.Join(f.data, "cluster")); len(got) != 1 || got["id"] != "copy-id\n" {
		t.Errorf("the restored cluster folder holds %v, want only the copy's id", got)
	}
	if left := leftovers(t, f.base); len(left) > 0 {
		t.Errorf("left beside the data: %v", left)
	}
}

// An agent that stopped during a carry leaves its work folder beside the
// data, with copies of the node's keys: Recover removes this restore's
// (RestoreState.Carry), and first puts a kept copy's own cluster folder back
// where the carry took it from. A work folder another restore kept on
// purpose, holding a kept copy's own cluster folder, is never touched: it is
// named in a WARN line and stays as it is.
func TestRecoverSettlesACarry(t *testing.T) {
	const name = "data.before-restore-20261101T120000Z"
	const ownWork, earlierWork = "data.cluster-carry-123", "data.cluster-carry-077"
	own := map[string]string{"id": "copy-id\n", "node/node.key": "the copy's node key"}
	earlierOwn := map[string]string{"id": "earlier-copy-id\n", "node/node.key": "an earlier copy's node key"}
	carriedFiles := map[string]string{"id": "live-id\n", "ca/ca.key": "live CA key", "restored": "2026-11-23T00:00:00Z\n"}
	// setup runs Recover on the state given, after prepare made the tree;
	// keep are the work folders that must be left, by name. It answers the
	// folder and what the agent logged.
	setup := func(t *testing.T, state string, prepare func(base, work string), keep ...string) (string, string) {
		t.Helper()
		base := t.TempDir()
		writeTree(t, filepath.Join(base, "data"), map[string]string{"live.txt": "live"})
		work := filepath.Join(base, ownWork)
		os.MkdirAll(work, 0o700)
		prepare(base, work)
		writeTree(t, filepath.Join(base, "state"), map[string]string{"restore.json": state})
		d := &fakeDocker{health: func() string { return "healthy" }}
		var logs bytes.Buffer
		a := NewAgent(AgentConfig{StateDir: filepath.Join(base, "state"), DataDir: filepath.Join(base, "data"), Container: "sitebin", Docker: d,
			Log: slog.New(slog.NewTextHandler(&logs, nil))})
		a.Recover(context.Background())
		if st := a.restoreState(); st.State != "failed" {
			t.Errorf("state = %+v", st)
		}
		if w := carryWorks(t, base); strings.Join(w, " ") != strings.Join(keep, " ") {
			t.Errorf("work folders left: %v, want %v", w, keep)
		}
		return base, logs.String()
	}
	stopping := `{"state":"stopping","copy":"` + name + `","carry":"` + ownWork + `"}`
	check := func(t *testing.T, base string) {
		t.Helper()
		if got := readTree(t, filepath.Join(base, name, "cluster")); len(got) != len(own) || got["id"] != own["id"] || got["node/node.key"] != own["node/node.key"] {
			t.Errorf("the copy's cluster folder holds %v, want its own %v", got, own)
		}
	}
	// earlier makes the work folder an earlier restore kept on purpose (its
	// undo failed, and its message named the folder): it holds that copy's
	// own cluster folder, its carried one placed. It answers the folder as
	// it is.
	earlier := func(t *testing.T, base string) storetest.Snapshot {
		t.Helper()
		w := filepath.Join(base, earlierWork)
		writeTree(t, filepath.Join(w, carryReplaced), earlierOwn)
		writeTree(t, w, map[string]string{carryPlacing: ""})
		return storetest.Take(t, w, storetest.Options{})
	}
	// names reports whether the log line names the path p, as written or as
	// slog's text handler quotes it (a quoted value escapes a backslash).
	names := func(line, p string) bool {
		return strings.Contains(line, p) || strings.Contains(line, strings.Trim(strconv.Quote(p), `"`))
	}
	// untouched checks that the earlier folder is as it was and that one
	// WARN line named it.
	untouched := func(t *testing.T, base string, before storetest.Snapshot, logs string) {
		t.Helper()
		if diff := storetest.Diff(before, storetest.Take(t, filepath.Join(base, earlierWork), storetest.Options{})); len(diff) > 0 {
			t.Errorf("the earlier restore's kept folder changed:\n%s", strings.Join(diff, "\n"))
		}
		var warns []string
		for _, l := range strings.Split(logs, "\n") {
			if strings.Contains(l, "level=WARN") {
				warns = append(warns, l)
			}
		}
		if len(warns) != 1 || !names(warns[0], filepath.Join(base, earlierWork)) {
			t.Errorf("want one WARN line naming %s, got:\n%s", filepath.Join(base, earlierWork), strings.Join(warns, "\n"))
		}
	}

	t.Run("the copy's folder is in the work folder", func(t *testing.T) {
		base, _ := setup(t, stopping, func(base, work string) {
			writeTree(t, filepath.Join(base, name), map[string]string{"copy.txt": "copy"})
			writeTree(t, filepath.Join(work, carryReplaced), own)
			writeTree(t, filepath.Join(work, "cluster"), carriedFiles)
			writeTree(t, work, map[string]string{carryPlacing: ""})
		})
		check(t, base)
	})
	t.Run("the carried folder is in the copy", func(t *testing.T) {
		base, _ := setup(t, stopping, func(base, work string) {
			writeTree(t, filepath.Join(base, name, "cluster"), carriedFiles)
			writeTree(t, filepath.Join(work, carryReplaced), own)
			writeTree(t, work, map[string]string{carryPlacing: ""})
		})
		check(t, base)
	})
	t.Run("a switch back moved the copy aside", func(t *testing.T) {
		const previous, failed = "data.before-restore-20261123T120000Z", "data.failed-restore-20261123T120500Z"
		state := `{"state":"starting","copy":"` + name + `","previous":"` + previous + `","failed":"` + failed + `","carry":"` + ownWork + `"}`
		base, _ := setup(t, state, func(base, work string) {
			if err := os.Rename(filepath.Join(base, "data"), filepath.Join(base, previous)); err != nil {
				t.Fatal(err)
			}
			writeTree(t, filepath.Join(base, failed), map[string]string{"copy.txt": "copy"})
			writeTree(t, filepath.Join(base, failed, "cluster"), carriedFiles)
			writeTree(t, filepath.Join(work, carryReplaced), own)
			writeTree(t, work, map[string]string{carryPlacing: ""})
		})
		if got := readTree(t, filepath.Join(base, failed, "cluster")); len(got) != len(own) || got["id"] != own["id"] || got["node/node.key"] != own["node/node.key"] {
			t.Errorf("the copy's cluster folder holds %v, want its own %v", got, own)
		}
		if b, _ := os.ReadFile(filepath.Join(base, "data", "live.txt")); string(b) != "live" {
			t.Errorf("the data from before is not back: live.txt = %q", b)
		}
	})
	t.Run("an extracted restore's work folder", func(t *testing.T) {
		setup(t, `{"state":"extracting","snapshot":"x","incoming":"data.restore-20261107T100000Z","carry":"`+ownWork+`"}`, func(base, work string) {
			writeTree(t, filepath.Join(work, "cluster"), carriedFiles)
		})
	})

	t.Run("an earlier restore's kept folder beside a copy's restore", func(t *testing.T) {
		var before storetest.Snapshot
		base, logs := setup(t, stopping, func(base, work string) {
			before = earlier(t, base)
			writeTree(t, filepath.Join(base, name, "cluster"), carriedFiles)
			writeTree(t, filepath.Join(work, carryReplaced), own)
			writeTree(t, work, map[string]string{carryPlacing: ""})
		}, earlierWork)
		check(t, base)
		untouched(t, base, before, logs)
	})
	t.Run("an earlier restore's kept folder beside a snapshot's restore", func(t *testing.T) {
		var before storetest.Snapshot
		base, logs := setup(t, `{"state":"extracting","snapshot":"x","incoming":"data.restore-20261107T100000Z","carry":"`+ownWork+`"}`, func(base, work string) {
			before = earlier(t, base)
			writeTree(t, filepath.Join(work, "cluster"), carriedFiles)
		}, earlierWork)
		untouched(t, base, before, logs)
	})
	t.Run("an older state that names no carry", func(t *testing.T) {
		// Nothing says which folder is this restore's: one that holds a
		// copy's own cluster folder stays (named in the WARN line), one that
		// holds only copies of the live keys goes.
		var before storetest.Snapshot
		const cut = "data.cluster-carry-200"
		base, logs := setup(t, `{"state":"stopping","copy":"`+name+`"}`, func(base, work string) {
			writeTree(t, filepath.Join(base, name), map[string]string{"copy.txt": "copy"})
			writeTree(t, filepath.Join(work, carryReplaced), earlierOwn)
			writeTree(t, filepath.Join(work, "cluster"), carriedFiles)
			writeTree(t, work, map[string]string{carryPlacing: ""})
			before = storetest.Take(t, work, storetest.Options{})
			writeTree(t, filepath.Join(base, cut, "cluster"), carriedFiles)
		}, ownWork)
		if diff := storetest.Diff(before, storetest.Take(t, filepath.Join(base, ownWork), storetest.Options{})); len(diff) > 0 {
			t.Errorf("the folder holding a copy's own cluster folder changed:\n%s", strings.Join(diff, "\n"))
		}
		if _, err := os.Lstat(filepath.Join(base, name, "cluster")); !os.IsNotExist(err) {
			t.Errorf("the copy was given a cluster folder: %v", err)
		}
		if n := strings.Count(logs, "level=WARN"); n != 1 || !names(logs, filepath.Join(base, ownWork)) {
			t.Errorf("want one WARN line naming %s, got %d:\n%s", filepath.Join(base, ownWork), n, logs)
		}
	})
}

// A restore records its carry's work folder as soon as it is made, so that
// Recover settles that one only.
func TestInstanceRestoreRecordsItsCarry(t *testing.T) {
	f := newAgentFixture(t, "healthy")
	memberCluster(t, f.data)
	f.post(t, "/v1/instance/restore", `{"copy":"`+f.keptCopy(t, copyCluster)+`"}`)
	st := waitRestore(t, f.a)
	if st.State != "done" || !strings.HasPrefix(st.Carry, carryWorkPrefix(filepath.Base(f.data))) {
		t.Errorf("state = %+v, want done with the carry's work folder", st)
	}
}

// An incoming cluster/id that is no regular file (a link, a folder) is
// refused on a node that is no member, with nothing changed: dropped, the
// next start would mint a new id and orphan the licence bound to it.
func TestInstanceRestoreRefusesAnIncomingIDThatIsNotAFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		more bool // the copy's cluster folder holds more than the id
		link bool
	}{{"a folder", false, false}, {"a folder beside an old membership", true, false}, {"a link", false, true}, {"a link beside an old membership", true, true}} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.link && runtime.GOOS == "windows" {
				t.Skip("symlinks need elevation on windows")
			}
			f := newAgentFixture(t, "healthy")
			writeTree(t, f.data, map[string]string{"cluster/id": "live-id\n"})
			var cluster map[string]string
			if tc.more {
				cluster = map[string]string{"cluster.json": `{"cluster_id":"old"}`, "node/node.key": "old key"}
			}
			name := f.keptCopy(t, cluster)
			id := filepath.Join(f.base, name, "cluster", "id")
			if tc.link {
				os.MkdirAll(filepath.Dir(id), 0o700)
				if err := os.Symlink("../copy.txt", id); err != nil {
					t.Fatal(err)
				}
			} else {
				writeTree(t, id, map[string]string{"x": "not an id"})
			}
			copyBefore := storetest.Take(t, filepath.Join(f.base, name), storetest.Options{})
			liveBefore := storetest.Take(t, f.data, storetest.Options{})
			f.post(t, "/v1/instance/restore", `{"copy":"`+name+`"}`)
			st := waitRestore(t, f.a)
			if st.State != "failed" || !strings.Contains(st.Message, "cluster/id") {
				t.Fatalf("state = %+v, want failed naming cluster/id", st)
			}
			if diff := storetest.Diff(copyBefore, storetest.Take(t, filepath.Join(f.base, name), storetest.Options{})); len(diff) > 0 {
				t.Errorf("the copy changed:\n%s", strings.Join(diff, "\n"))
			}
			if diff := storetest.Diff(liveBefore, storetest.Take(t, f.data, storetest.Options{})); len(diff) > 0 {
				t.Errorf("the data changed:\n%s", strings.Join(diff, "\n"))
			}
			if left := leftovers(t, f.base); len(left) > 0 {
				t.Errorf("left beside the data: %v", left)
			}
		})
	}
}
