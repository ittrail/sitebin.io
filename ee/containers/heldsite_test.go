//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster"
	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/porttest"
	"github.com/ittrail/sitebin.io/internal/store"
)

// An older version can leave a record that says a project ran, but neither with
// which file nor with which services. A start that fails on it, whatever the
// reason, must not make the project one that never ran: the cluster's writer
// would hand the site out without its database, and the other nodes would delete
// theirs. The record and the hold are the real ones here.
func TestAFailedStartKeepsTheSiteHeldBack(t *testing.T) {
	dir := t.TempDir()
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-a", Address: "127.0.0.1:7001", Now: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	st, err := store.New(dir, "sitebin.example", 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	api, err := httpapi.New(config.Config{BaseDomain: "sitebin.example", HTTPOnly: true}, st, []byte("0123456789abcdef0123456789abcdef"), nil)
	if err != nil {
		t.Fatal(err)
	}
	r := newRig(t)
	r.m.sites, r.m.dataDir = api.SiteService(), dir

	at := time.Now().Add(-time.Minute).UTC()
	site := func(compose string) string {
		s, _, err := st.Create()
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Update(s, func(m *store.Meta) error {
			m.OwnerAccountID, m.Mode = "acct", store.ModeContainer
			m.Container = &store.ContainerMeta{Enabled: true, Status: store.ContainerError, Message: "could not start", AppliedAt: &at}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(s.FilesDir(), store.ComposeFile), []byte(compose), 0o644); err != nil {
			t.Fatal(err)
		}
		return s.ViewID
	}
	readable, broken := site(mysqlProject), site("services: [")
	if err := dbreplica.SaveChecked(dir, dbreplica.Checked{Epoch: 1, Open: map[string][]string{broken: nil}}); err != nil {
		t.Fatal(err)
	}
	want := []string{readable + "/data no-copy", broken + "/ unknown"}
	slices.Sort(want)
	held := func(when string) {
		t.Helper()
		rep, err := cluster.Status(dir, ComposeServices)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, h := range rep.Held {
			got = append(got, fmt.Sprintf("%s/%s %s", h.Site, h.Folder, h.Reason))
		}
		if slices.Sort(got); !slices.Equal(got, want) || rep.HeldError != "" {
			t.Errorf("%s: held back %v, %s; want %v", when, got, rep.HeldError, want)
		}
	}
	held("before")

	r.eng.createErr = errors.New("no space left on device")
	for _, when := range []string{"after a failed start", "after another one"} {
		for _, id := range []string{readable, broken} {
			r.reconcile(t, id, true)
			s, err := st.ByViewID(id)
			if err != nil {
				t.Fatal(err)
			}
			if c := s.Meta.Container; c.Status != store.ContainerError || c.AppliedAt == nil || !c.AppliedAt.Equal(at) {
				t.Errorf("%s: %s, last started at %v, want %v", when, c.Status, c.AppliedAt, at)
			}
		}
		held(when)
	}

	// A start that works says it all again.
	r.eng.createErr = nil
	r.reconcile(t, readable, true)
	s, err := st.ByViewID(readable)
	if err != nil {
		t.Fatal(err)
	}
	if c := s.Meta.Container; c.Status != store.ContainerRunning || !c.AppliedAt.After(at) || c.RanHash != fullHash(mysqlProject) || !strings.Contains(fmt.Sprint(c.Services), "data:/var/lib/mysql") {
		t.Errorf("after a start: %+v", c)
	}
}

// An older version can also have lost that a project ran at all. Once a cluster's
// writer has found that out by the database that is here, a dump that waits from a
// backup is the older one, though no file is newer than it, and a start that fails
// does not lose it again.
func TestAProjectFoundToHaveRunKeepsItsDatabase(t *testing.T) {
	r := newRestoreRig(t, mysqlProject, "mysql")
	dir := r.m.dataDir
	if _, err := cluster.Init(dir, cluster.InitOptions{Name: "node-a", Address: "127.0.0.1:7001", Now: time.Now().Add(-time.Hour)}); err != nil {
		t.Fatal(err)
	}
	site, old := filepath.Join(dir, "sites", siteA), time.Now().Add(-2*time.Hour)
	for name, text := range map[string]string{
		"sites/" + siteA + "/meta.json":                  `{"id":"` + siteA + `","mode":"container","container":{"enabled":true,"status":"error"}}`,
		"sites/" + siteA + "/files/data/ibdata1":         "the database",
		"sites/" + siteA + "/files/" + store.ComposeFile: mysqlProject,
	} {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := errors.Join(os.MkdirAll(filepath.Dir(path), 0o755), os.WriteFile(path, []byte(text), 0o644), os.Chtimes(path, old, old)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chtimes(filepath.Join(site, "files", "data"), old, old); err != nil {
		t.Fatal(err)
	}
	port := porttest.Hold(t)
	ctx, stop := context.WithCancel(context.Background())
	port.Release()
	n, err := cluster.Boot(ctx, dir, func(key string) string {
		return map[string]string{"SITEBIN_CLUSTER_LISTEN": port.Addr(), "SITEBIN_CLUSTER_ADDRESS": port.Addr()}[key]
	}, cluster.Options{ComposeServices: ComposeServices})
	if err != nil || n == nil {
		t.Fatalf("Boot = %v, %v", n, err)
	}
	n.NoteLostRuns(r.sites)
	stop()
	<-n.Done()
	found := r.state()
	if found.AppliedAt.IsZero() || found.RanHash != store.RanUnknown {
		t.Fatalf("the record is %+v", found)
	}

	r.capErr = errors.New("the plans do not answer")
	r.reconcile(t, siteA, true)
	if st := r.state(); st.Status != store.ContainerError || !st.AppliedAt.Equal(found.AppliedAt) || st.RanHash != store.RanUnknown {
		t.Errorf("after a failed start: %+v", st)
	}
	r.capErr = nil
	r.reconcile(t, siteA, true)
	if got := r.sites.steps(); got != "keep db" || len(r.imports) != 0 {
		t.Errorf("steps = %q, %d imports", got, len(r.imports))
	}
	if st := r.state(); st.Status != store.ContainerRunning || st.RanHash != fullHash(mysqlProject) {
		t.Errorf("after a start: %+v", st)
	}
}
