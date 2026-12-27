package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/cleanup"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// fakeRuntime records what the core asked of the container runtime.
type fakeRuntime struct {
	mu       sync.Mutex
	allowErr error
	stopErr  error
	onStop   func(id string)
	kicked   []string
	stopped  []string
	logs     string
	usage    map[string]ext.ContainerUsage

	reclaimed  []string // the sites and folders Reclaim was asked for
	onReclaim  func()
	reclaimErr error
}

func (r *fakeRuntime) Allowed(string) error { return r.allowErr }
func (r *fakeRuntime) Kick(id string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.kicked = append(r.kicked, id)
}
func (r *fakeRuntime) Stop(id string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.stopped = append(r.stopped, id)
	if r.onStop != nil {
		r.onStop(id)
	}
	return r.stopErr
}
func (r *fakeRuntime) Reclaim(_ context.Context, viewID, files string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reclaimed = append(r.reclaimed, viewID+" "+files)
	if r.onReclaim != nil {
		r.onReclaim()
	}
	return r.reclaimErr
}
func (r *fakeRuntime) Usage(viewID string) (ext.ContainerUsage, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	u, ok := r.usage[viewID]
	return u, ok
}
func (r *fakeRuntime) Logs(_ context.Context, _, service string, _ int) (string, error) {
	if service != "app" {
		return "", errors.New("no service " + service)
	}
	return r.logs, nil
}

// containerProvider is the fake provider plus a container runtime.
type containerProvider struct {
	*fakeProvider
	rt *fakeRuntime
}

func (c containerProvider) Containers() ext.ContainerRuntime {
	if c.rt == nil {
		return nil
	}
	return c.rt
}

func withContainers(t *testing.T, rt *fakeRuntime) {
	t.Helper()
	ext.Register(containerProvider{fakeProvider: &fakeProvider{enabled: true, owner: "acct-1", domainsOK: true}, rt: rt})
	t.Cleanup(ext.Reset)
}

func (e *env) putJSON(t *testing.T, editID, pw string, body any) *httptest.ResponseRecorder {
	t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest("PUT", "/api/sites/"+editID, bytes.NewReader(b))
	req.Header.Set("X-Edit-Password", pw)
	req.Header.Set("Content-Type", "application/json")
	return e.public(t, req)
}

// upload sends files to the site as the edit page does.
func (e *env) upload(t *testing.T, edit, pw, query string, files map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	body, ct := filesBody(t, nil, files, nil)
	req := authed(httptest.NewRequest("POST", "/api/sites/"+edit+"/files"+query, body), pw)
	req.Header.Set("Content-Type", ct)
	return e.public(t, req)
}

func (e *env) call(t *testing.T, method, path, pw string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("X-Edit-Password", pw)
	return e.public(t, req)
}

func TestContainerModeRefusedInCommunityBuild(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "container"})
	if w.Code != 403 || !strings.Contains(w.Body.String(), "Enterprise") {
		t.Fatalf("community: %d %s", w.Code, w.Body)
	}
	w = e.call(t, "POST", "/api/sites/"+editIDFrom(t, c.EditURL)+"/containers/start", c.EditPassword, nil)
	if w.Code != 403 {
		t.Errorf("community start: %d", w.Code)
	}
}

func TestContainerModeRefusedWithoutRuntime(t *testing.T) {
	ext.Register(containerProvider{fakeProvider: &fakeProvider{enabled: true, owner: "acct-1"}})
	defer ext.Reset()
	e := newEnv(t, nil)
	c := e.createSite(t, nil, nil)
	w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "container"})
	if w.Code != 403 {
		t.Fatalf("runtime off: %d %s", w.Code, w.Body)
	}
}

func TestContainerModeRefusedForAnonymousAndByPlan(t *testing.T) {
	rt := &fakeRuntime{}
	ext.Register(containerProvider{fakeProvider: &fakeProvider{enabled: true}, rt: rt})
	e := newEnv(t, nil)
	c := e.createSite(t, nil, nil)
	w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "container"})
	if w.Code != 403 || !strings.Contains(w.Body.String(), "account") {
		t.Fatalf("anonymous: %d %s", w.Code, w.Body)
	}
	ext.Reset()

	rt = &fakeRuntime{allowErr: errors.New("your Free plan has no containers")}
	withContainers(t, rt)
	c = e.createSite(t, nil, nil)
	w = e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "container"})
	if w.Code != 403 || !strings.Contains(w.Body.String(), "Free plan") {
		t.Fatalf("plan: %d %s", w.Code, w.Body)
	}
	if len(rt.kicked) != 0 {
		t.Error("a refused site was kicked")
	}
}

func TestEnterAndLeaveContainerMode(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)

	w := e.putJSON(t, edit, c.EditPassword, map[string]any{"mode": "container"})
	if w.Code != 200 {
		t.Fatalf("enter: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.Mode != store.ModeContainer || site.Meta.Container == nil || !site.Meta.Container.Enabled {
		t.Fatalf("meta after enter: %+v", site.Meta.Container)
	}
	if len(rt.kicked) != 1 || rt.kicked[0] != c.ID {
		t.Errorf("kicked = %v", rt.kicked)
	}
	var payload struct {
		Container struct {
			Available bool   `json:"available"`
			Enabled   bool   `json:"enabled"`
			Status    string `json:"status"`
		} `json:"container"`
		Usage struct {
			MaxFiles int `json:"max_files"`
		} `json:"usage"`
	}
	json.Unmarshal(w.Body.Bytes(), &payload)
	if !payload.Container.Available || !payload.Container.Enabled || payload.Container.Status != "starting" {
		t.Errorf("payload container = %+v", payload.Container)
	}
	if payload.Usage.MaxFiles != 0 {
		t.Errorf("container site reports a file cap of %d", payload.Usage.MaxFiles)
	}

	// A link a container left behind must be gone before Caddy serves files.
	linked := os.Symlink(t.TempDir(), filepath.Join(site.FilesDir(), "out")) == nil

	w = e.putJSON(t, edit, c.EditPassword, map[string]any{"mode": "webserver"})
	if w.Code != 200 {
		t.Fatalf("leave: %d %s", w.Code, w.Body)
	}
	if len(rt.stopped) != 1 {
		t.Errorf("stopped = %v", rt.stopped)
	}
	site, _ = e.st.ByViewID(c.ID)
	if site.Meta.Mode != store.ModeWebserver || site.Meta.Container.Enabled {
		t.Errorf("meta after leave: mode=%s %+v", site.Meta.Mode, site.Meta.Container)
	}
	if linked {
		if _, err := os.Lstat(filepath.Join(site.FilesDir(), "out")); !os.IsNotExist(err) {
			t.Error("a container's link survived leaving container mode")
		}
	}
}

// That a project has run says nothing once its site was out of container mode:
// nobody keeps with what it ran, and its folders are the site's files.
func TestAProjectBeginsAnewAfterAnotherMode(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	edit := editIDFrom(t, c.EditURL)
	ran := func() *time.Time {
		t.Helper()
		site, err := e.st.ByViewID(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return site.Meta.Container.AppliedAt
	}
	mode := func(mode string) {
		t.Helper()
		if w := e.putJSON(t, edit, c.EditPassword, map[string]any{"mode": mode}); w.Code != 200 {
			t.Fatalf("%s: %d %s", mode, w.Code, w.Body)
		}
	}
	if err := e.api.SiteService().SetContainerState(c.ID, ext.ContainerState{Status: store.ContainerRunning, AppliedAt: time.Now(),
		Services: []ext.ContainerService{{Name: "db", Image: "mysql-8.4"}}}); err != nil {
		t.Fatal(err)
	}
	if ran() == nil {
		t.Fatal("the project has not run")
	}
	mode("webserver")
	if at := ran(); at != nil {
		t.Errorf("out of container mode, the project still counts as started at %s", at)
	}

	// An older version left it there.
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	if err := e.st.Update(site, func(m *store.Meta) error { m.Container.AppliedAt = &at; return nil }); err != nil {
		t.Fatal(err)
	}
	mode("container")
	if at := ran(); at != nil {
		t.Errorf("back in container mode, the project counts as started at %s", at)
	}
}

func TestLeavingContainerModeWaitsForTheContainers(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	rt.stopErr = errors.New("docker is down")
	w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "webserver"})
	if w.Code != 503 {
		t.Fatalf("leave with docker down: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.Mode != store.ModeContainer {
		t.Error("the mode changed although the containers are still running")
	}
	if !site.Meta.Container.Enabled {
		t.Error("the site no longer wants its containers although it stays in container mode")
	}
}

// A project the runtime leaves running, because its owner would lose data with
// it, stays as it is, and whoever wanted it stopped reads why.
func TestAProjectThatRunsOnIsNotStopped(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	edit := editIDFrom(t, c.EditURL)
	started(t, e, c.ID)
	rt.stopErr = &ext.StopRefused{Reason: "export the data first"}
	for name, ask := range map[string]func() *httptest.ResponseRecorder{
		"stop": func() *httptest.ResponseRecorder {
			return e.call(t, "POST", "/api/sites/"+edit+"/containers/stop", c.EditPassword, nil)
		},
		"another mode": func() *httptest.ResponseRecorder {
			return e.putJSON(t, edit, c.EditPassword, map[string]any{"mode": "webserver"})
		},
	} {
		before, _ := e.st.ByViewID(c.ID)
		if w := ask(); w.Code != 409 || !strings.Contains(w.Body.String(), "export the data first") {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
		site, _ := e.st.ByViewID(c.ID)
		if m := site.Meta; m.Mode != store.ModeContainer || !m.Container.Enabled {
			t.Errorf("%s: mode %s, %+v; want the project wanted as before", name, m.Mode, m.Container)
		}
		if seq := before.Meta.Container.RestartSeq; name == "stop" && site.Meta.Container.RestartSeq != seq {
			t.Errorf("%s: the project would be started again", name)
		}
	}
	// Deleting the site is another matter.
	if w := e.call(t, "DELETE", "/api/sites/"+edit, c.EditPassword, nil); w.Code != 200 {
		t.Errorf("delete: %d %s", w.Code, w.Body)
	}
}

// started is what a Start does to a site's settings.
func started(t *testing.T, e *env, viewID string) {
	t.Helper()
	site, err := e.st.ByViewID(viewID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.Container.Enabled = true
		m.Container.RestartSeq++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Files are served only of a project that is stopped: one started while the
// mode is being changed keeps the site in container mode, and runs.
func TestAProjectStartedDuringAModeChangeStaysAContainerSite(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000", "api:8080"}); err != nil {
		t.Fatal(err)
	}
	before, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	rt.kicked = nil
	rt.onStop = func(id string) { started(t, e, id) }
	w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "webserver"})
	if w.Code != 409 {
		t.Fatalf("leave = %d %s, want a 409", w.Code, w.Body)
	}
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if m := site.Meta; m.Mode != store.ModeContainer || !m.Container.Enabled || m.Container.RestartSeq < 2 || len(rt.kicked) != 1 {
		t.Errorf("mode %s, %+v, kicked %v; want the project wanted and applied anew", m.Mode, m.Container, rt.kicked)
	}
	if !slices.Equal(site.Meta.Addresses, before.Meta.Addresses) {
		t.Errorf("the project's addresses went from %+v to %+v", before.Meta.Addresses, site.Meta.Addresses)
	}
	rt.onStop = nil
	if w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "webserver"}); w.Code != 200 {
		t.Fatalf("leave again = %d %s", w.Code, w.Body)
	}
	if site, _ = e.st.ByViewID(c.ID); site.Meta.Mode != store.ModeWebserver || site.Meta.Addresses != nil {
		t.Errorf("after leaving: mode %s, addresses %+v", site.Meta.Mode, site.Meta.Addresses)
	}
}

// A site that left container mode has left it: that its ports' addresses could
// not be cleared changes nothing for the owner, and the sweep clears them.
func TestLeavingContainerModeWithoutClearingTheAddresses(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000", "api:8080"}); err != nil {
		t.Fatal(err)
	}
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	meta := filepath.Join(filepath.Dir(site.FilesDir()), "meta.json")
	e.st.SetWriteCheck(func() error { // refuses one write, the first after the mode's
		if b, err := os.ReadFile(meta); err != nil || !bytes.Contains(b, []byte(`"mode": "webserver"`)) && !bytes.Contains(b, []byte(`"mode":"webserver"`)) {
			return err
		}
		e.st.SetWriteCheck(nil)
		return errors.New("no writes now")
	})
	defer e.st.SetWriteCheck(nil)
	if w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "webserver"}); w.Code != 200 {
		t.Errorf("leave = %d %s", w.Code, w.Body)
	}
	site, err = e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if site.Meta.Mode != store.ModeWebserver || len(site.Meta.Addresses) == 0 {
		t.Fatalf("mode %s, addresses %+v; want a file site whose addresses were not cleared", site.Meta.Mode, site.Meta.Addresses)
	}
	if _, err := cleanup.Sweep(e.st, time.Now(), cleanup.Options{}); err != nil {
		t.Fatal(err)
	}
	if site, _ = e.st.ByViewID(c.ID); site.Meta.Addresses != nil {
		t.Errorf("after the sweep: addresses %+v", site.Meta.Addresses)
	}
}

// A request that read the site before it became a container site has stopped
// no project, so it does not switch the site to files.
func TestAModeChangeStopsTheProjectItLeaves(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	old, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "container"}); w.Code != 200 {
		t.Fatalf("enter: %d %s", w.Code, w.Body)
	}
	mode, name := store.ModeViewer, "renamed"
	err = e.api.applySettings(old, updateSet{Mode: &mode, Name: &name})
	var ae *apiError
	if !asAPIError(err, &ae) || ae.code != 409 {
		t.Errorf("applySettings = %v, want a 409", err)
	}
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if site.Meta.Mode != store.ModeContainer || !site.Meta.Container.Enabled || site.Meta.Name != "" {
		t.Errorf("mode %s, name %q, %+v; want nothing changed", site.Meta.Mode, site.Meta.Name, site.Meta.Container)
	}
}

// A mode change refused for another setting in the same request leaves the
// project running.
func TestARefusedModeChangeStartsTheProjectAgain(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	rt.kicked = nil
	if w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "webserver", "cache": "sometimes"}); w.Code != 400 {
		t.Fatalf("leave = %d %s, want a 400", w.Code, w.Body)
	}
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if site.Meta.Mode != store.ModeContainer || !site.Meta.Container.Enabled || len(rt.kicked) != 1 {
		t.Errorf("mode %s, %+v, kicked %v; want the project running again", site.Meta.Mode, site.Meta.Container, rt.kicked)
	}
}

// Every write that wants the project started is a new order to the runtime,
// entering container mode again with the same file included.
func TestEnteringContainerModeAgainIsANewStart(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	seq := func() int {
		t.Helper()
		site, err := e.st.ByViewID(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		return site.Meta.Container.RestartSeq
	}
	before := seq()
	for _, mode := range []string{"webserver", "container"} {
		if w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": mode}); w.Code != 200 {
			t.Fatalf("%s: %d %s", mode, w.Code, w.Body)
		}
	}
	if after := seq(); after <= before {
		t.Errorf("restart_seq went from %d to %d", before, after)
	}
}

// Start on a site that is a file site by now wants no project.
func TestStartAfterTheSiteLeftContainerMode(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	old, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w := e.putJSON(t, editIDFrom(t, c.EditURL), c.EditPassword, map[string]any{"mode": "webserver"}); w.Code != 200 {
		t.Fatalf("leave: %d %s", w.Code, w.Body)
	}
	rt.kicked = nil
	w, r := httptest.NewRecorder(), httptest.NewRequest("POST", "/", nil)
	r.SetPathValue("action", "start")
	e.api.containerAction(w, r, old)
	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if w.Code != 409 || site.Meta.Container.Enabled || len(rt.kicked) != 0 {
		t.Errorf("start = %d, %+v, kicked %v; want a 409 and nothing wanted", w.Code, site.Meta.Container, rt.kicked)
	}
}

// running marks a site's project as running with the given services, the
// way the runtime would report it.
func running(t *testing.T, e *env, viewID string, services ...ext.ContainerService) {
	t.Helper()
	if err := e.api.SiteService().SetContainerState(viewID, ext.ContainerState{Status: store.ContainerRunning, Services: services}); err != nil {
		t.Fatal(err)
	}
}

// serviceHost is where the runtime records that a site's service answers: its
// container's name on the project's network.
func serviceHost(viewID, service string) string {
	return "sb-" + viewID + "-" + service + ".sb-" + viewID
}

func authzFor(t *testing.T, e *env, host string, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest("GET", "/internal/authz", nil)
	req.Header.Set("X-Forwarded-Host", host)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return e.internal(t, req)
}

func TestAuthzRoutesContainerSites(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	viewHost := c.ID + "." + e.cfg.ViewDomain

	// Enabled but not yet running: never served from the files.
	if w := authzFor(t, e, viewHost, nil); w.Code != 503 || w.Header().Get(upstreamHeader) != "" {
		t.Fatalf("starting: %d %q", w.Code, w.Header().Get(upstreamHeader))
	}

	running(t, e, c.ID,
		ext.ContainerService{Name: "app", Host: serviceHost(c.ID, "app"), Ports: []int{3000, 3001}},
		ext.ContainerService{Name: "api", Host: serviceHost(c.ID, "api"), Ports: []int{8080}},
		ext.ContainerService{Name: "db", Host: serviceHost(c.ID, "db")},
	)
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000", "app:3001", "api:8080"}); err != nil {
		t.Fatal(err)
	}
	w := authzFor(t, e, viewHost, nil)
	if w.Code != 200 || w.Header().Get(upstreamHeader) != serviceHost(c.ID, "app")+":3000" {
		t.Fatalf("running: %d %q", w.Code, w.Header().Get(upstreamHeader))
	}
	// Every further port has a generated address of its own.
	site, _ := e.st.ByViewID(c.ID)
	for endpoint, want := range map[string]string{"app:3001": serviceHost(c.ID, "app") + ":3001", "api:8080": serviceHost(c.ID, "api") + ":8080"} {
		var label string
		for _, a := range site.Meta.Addresses {
			if a.Endpoint == endpoint {
				label = a.Label
			}
		}
		if label == "" || label == c.ID {
			t.Fatalf("%s has no address of its own: %+v", endpoint, site.Meta.Addresses)
		}
		if w := authzFor(t, e, label+"."+e.cfg.ViewDomain, nil); w.Code != 200 || w.Header().Get(upstreamHeader) != want {
			t.Errorf("%s: %d %q, want %s", endpoint, w.Code, w.Header().Get(upstreamHeader), want)
		}
	}
	if w := authzFor(t, e, "zzzzzzzzzzzzzzzzzzzzzzzzzz."+e.cfg.ViewDomain, nil); w.Code != 404 || w.Header().Get(upstreamHeader) != "" {
		t.Errorf("an unknown label: %d %q", w.Code, w.Header().Get(upstreamHeader))
	}
	// Path views never proxy.
	if w := authzFor(t, e, "sitebin.example", map[string]string{"X-Sitebin-View": c.ID}); w.Code != 404 {
		t.Errorf("path view: %d", w.Code)
	}
	// Stopped: 503 again.
	e.st.Update(site, func(m *store.Meta) error { m.Container.Enabled = false; return nil })
	if w := authzFor(t, e, viewHost, nil); w.Code != 503 {
		t.Errorf("stopped: %d", w.Code)
	}
}

func TestAuthzContainerSiteWithNothingMappedIsNotServed(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	running(t, e, c.ID, ext.ContainerService{Name: "db", Host: serviceHost(c.ID, "db")})
	w := authzFor(t, e, c.ID+"."+e.cfg.ViewDomain, nil)
	if w.Code != 404 || w.Header().Get(upstreamHeader) != "" {
		t.Fatalf("unmapped: %d %q", w.Code, w.Header().Get(upstreamHeader))
	}
}

func TestAuthzFileSitesUnchanged(t *testing.T) {
	e := newEnv(t, nil)
	c := e.createSite(t, nil, map[string]string{"index.html": "x"})
	w := authzFor(t, e, c.ID+"."+e.cfg.ViewDomain, nil)
	if w.Code != 200 || w.Header().Get(upstreamHeader) != "" {
		t.Fatalf("file site: %d %q", w.Code, w.Header().Get(upstreamHeader))
	}
}

func TestContainerActionsAndLogs(t *testing.T) {
	rt := &fakeRuntime{logs: "listening on 3000\n"}
	withContainers(t, rt)
	e := newEnv(t, nil)
	web := e.createSite(t, nil, nil)
	if w := e.call(t, "POST", "/api/sites/"+editIDFrom(t, web.EditURL)+"/containers/start", web.EditPassword, nil); w.Code != 409 {
		t.Errorf("start on a web site: %d", w.Code)
	}

	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	base := "/api/sites/" + editIDFrom(t, c.EditURL) + "/containers/"
	if w := e.call(t, "POST", base+"restart", c.EditPassword, nil); w.Code != 202 {
		t.Fatalf("restart: %d %s", w.Code, w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	if site.Meta.Container.RestartSeq != 2 { // the first is entering the mode
		t.Errorf("restart_seq = %d", site.Meta.Container.RestartSeq)
	}
	if w := e.call(t, "POST", base+"stop", c.EditPassword, nil); w.Code != 202 {
		t.Fatalf("stop: %d %s", w.Code, w.Body)
	}
	site, _ = e.st.ByViewID(c.ID)
	if site.Meta.Container.Enabled || len(rt.stopped) != 1 {
		t.Errorf("after stop: enabled=%v stopped=%v", site.Meta.Container.Enabled, rt.stopped)
	}
	if w := e.call(t, "POST", base+"start", c.EditPassword, nil); w.Code != 202 {
		t.Fatalf("start: %d", w.Code)
	}
	site, _ = e.st.ByViewID(c.ID)
	if !site.Meta.Container.Enabled || site.Meta.Container.RestartSeq != 3 {
		t.Errorf("after start: %+v", site.Meta.Container)
	}
	if w := e.call(t, "POST", base+"explode", c.EditPassword, nil); w.Code != 404 {
		t.Errorf("unknown action: %d", w.Code)
	}
	w := e.call(t, "GET", base+"app/logs?tail=50", c.EditPassword, nil)
	if w.Code != 200 || w.Body.String() != "listening on 3000\n" {
		t.Errorf("logs: %d %q", w.Code, w.Body)
	}
	if w := e.call(t, "GET", base+"nope/logs", c.EditPassword, nil); w.Code != 404 {
		t.Errorf("logs of unknown service: %d", w.Code)
	}
	if w := e.call(t, "POST", base+"start", "wrong", nil); w.Code != 401 {
		t.Errorf("wrong password: %d", w.Code)
	}

	// The plan is checked again on start.
	rt.allowErr = errors.New("plan limit")
	if w := e.call(t, "POST", base+"start", c.EditPassword, nil); w.Code != 403 {
		t.Errorf("start past the plan: %d", w.Code)
	}
}

// A container site's domains are managed like a file site's — the edit page,
// the API, MCP — and each serves one of the app's HTTP ports. The compose
// file never names one.
func TestContainerSiteDomainsServePorts(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	edit := editIDFrom(t, c.EditURL)
	running(t, e, c.ID,
		ext.ContainerService{Name: "app", Host: serviceHost("x", "app"), Ports: []int{3000}},
		ext.ContainerService{Name: "api", Host: serviceHost("x", "api"), Ports: []int{8080}},
	)
	ss := e.api.SiteService()
	if err := ss.SyncContainerEndpoints(c.ID, []string{"app:3000", "api:8080"}); err != nil {
		t.Fatal(err)
	}
	upstream := func(host string) (int, string) {
		w := authzFor(t, e, host, nil)
		return w.Code, w.Header().Get(upstreamHeader)
	}

	// Added without a target: the port of the site's own address.
	if w := e.call(t, "POST", "/api/sites/"+edit+"/domains", c.EditPassword, map[string]string{"domain": "a.example.com"}); w.Code != 200 {
		t.Fatalf("add on a container site: %d %s", w.Code, w.Body)
	}
	if w := e.call(t, "POST", "/api/sites/"+edit+"/domains", c.EditPassword, map[string]string{"domain": "b.example.com", "target": "api:8080"}); w.Code != 200 {
		t.Fatalf("add with a target: %d %s", w.Code, w.Body)
	}
	if w := e.call(t, "POST", "/api/sites/"+edit+"/domains", c.EditPassword, map[string]string{"domain": "c.example.com", "target": "db:3306"}); w.Code != 400 || !strings.Contains(w.Body.String(), "app:3000, api:8080") {
		t.Errorf("an undeclared target: %d %s", w.Code, w.Body)
	}
	if site, _ := e.st.ByViewID(c.ID); site.HasDomainClaim("c.example.com") {
		t.Error("a refused target still claimed the domain")
	}
	if code, up := upstream("a.example.com"); code != 200 || up != serviceHost("x", "app")+":3000" {
		t.Errorf("a: %d %q", code, up)
	}
	if code, up := upstream("b.example.com"); code != 200 || up != serviceHost("x", "api")+":8080" {
		t.Errorf("b: %d %q", code, up)
	}

	// Pointed at another port, without touching the compose file.
	if w := e.call(t, "PUT", "/api/sites/"+edit+"/domains/b.example.com/target", c.EditPassword, map[string]string{"endpoint": "app:3000"}); w.Code != 200 {
		t.Fatalf("target: %d %s", w.Code, w.Body)
	}
	if code, up := upstream("b.example.com"); code != 200 || up != serviceHost("x", "app")+":3000" {
		t.Errorf("b after the target change: %d %q", code, up)
	}
	if w := e.call(t, "PUT", "/api/sites/"+edit+"/domains/b.example.com/target", c.EditPassword, map[string]string{"endpoint": "nope:1"}); w.Code != 400 {
		t.Errorf("an undeclared target: %d %s", w.Code, w.Body)
	}

	// Redirects and the generated addresses work as on a file site — before
	// the gate.
	if w := e.call(t, "PUT", "/api/sites/"+edit+"/domains/b.example.com/redirect", c.EditPassword, map[string]any{"to": "a.example.com"}); w.Code != 200 {
		t.Fatalf("redirect: %d %s", w.Code, w.Body)
	}
	if w := e.putJSON(t, edit, c.EditPassword, map[string]any{"view_password": "sesame"}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := authzFor(t, e, "b.example.com", map[string]string{"X-Forwarded-Uri": "/x?y=1"}); w.Code != 301 || w.Header().Get("Location") != e.api.cfg.SiteURL("a.example.com")+"/x?y=1" {
		t.Errorf("b → a: %d %q", w.Code, w.Header().Get("Location"))
	}
	if code, _ := upstream("a.example.com"); code != 401 {
		t.Errorf("the target is gated: %d", code)
	}
	if w := e.putJSON(t, edit, c.EditPassword, map[string]any{"view_password": ""}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if w := e.call(t, "PUT", "/api/sites/"+edit+"/view-address", c.EditPassword, map[string]any{"mode": "off", "endpoint": "api:8080"}); w.Code != 400 {
		t.Errorf("off for a port no domain serves: %d %s", w.Code, w.Body)
	}
	if w := e.call(t, "PUT", "/api/sites/"+edit+"/view-address", c.EditPassword, map[string]any{"mode": "off"}); w.Code != 200 {
		t.Fatalf("own address off: %d %s", w.Code, w.Body)
	}
	if code, _ := upstream(c.ID + "." + e.cfg.ViewDomain); code != 404 {
		t.Errorf("an own address that is off: %d", code)
	}
	w := e.call(t, "PUT", "/api/sites/"+edit+"/view-address", c.EditPassword, map[string]any{"mode": "redirect", "to": "a.example.com", "code": 302, "endpoint": "api:8080"})
	if w.Code != 200 {
		t.Fatalf("api's address → a: %d %s", w.Code, w.Body)
	}
	var p struct {
		ViewAddress struct{ Mode string } `json:"view_address"`
		Addresses   []struct {
			Endpoint, URL, Mode, To string
			Own                     bool
			Code                    int
			InEffect                bool `json:"in_effect"`
		} `json:"addresses"`
		DomainTargets map[string]struct {
			Endpoint string
			Declared bool
		} `json:"domain_targets"`
		Container struct {
			Services []struct {
				Name  string
				Ports []int
			}
		}
	}
	if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
		t.Fatal(err)
	}
	if p.ViewAddress.Mode != "off" || len(p.Addresses) != 2 || !p.Addresses[0].Own || p.Addresses[0].Mode != "off" ||
		p.Addresses[1].Endpoint != "api:8080" || p.Addresses[1].Mode != "redirect" || p.Addresses[1].Code != 302 || !p.Addresses[1].InEffect {
		t.Errorf("payload addresses = %+v, view_address %+v", p.Addresses, p.ViewAddress)
	}
	if p.DomainTargets["a.example.com"].Endpoint != "app:3000" || !p.DomainTargets["a.example.com"].Declared {
		t.Errorf("payload targets = %+v", p.DomainTargets)
	}
	if len(p.Container.Services) != 2 || len(p.Container.Services[1].Ports) != 1 || p.Container.Services[1].Ports[0] != 8080 {
		t.Errorf("payload services = %+v", p.Container.Services)
	}
	apiHost := strings.TrimPrefix(strings.TrimPrefix(strings.TrimSuffix(p.Addresses[1].URL, "/"), "http://"), "https://")
	if w := authzFor(t, e, apiHost, nil); w.Code != 302 || !strings.HasPrefix(w.Header().Get("Location"), e.api.cfg.SiteURL("a.example.com")+"/") {
		t.Errorf("api's address %s: %d %q", apiHost, w.Code, w.Header().Get("Location"))
	}

	// MCP: the same paths.
	cs := mcpClient(t, e, nil)
	res := mcpCall(t, cs, "add_domain", map[string]any{"edit_id": edit, "edit_password": c.EditPassword, "domain": "d.example.com", "target": "api:8080"})
	if res.IsError || !strings.Contains(mcpText(res), `"domain_targets"`) || !strings.Contains(mcpText(res), `"addresses"`) {
		t.Errorf("MCP add_domain with a target: %s", mcpText(res))
	}
	if res := mcpCall(t, cs, "set_domain_target", map[string]any{"edit_id": edit, "edit_password": c.EditPassword, "domain": "d.example.com", "target": "app:3000"}); res.IsError {
		t.Errorf("MCP set_domain_target: %s", mcpText(res))
	}
	if res := mcpCall(t, cs, "set_view_address", map[string]any{"edit_id": edit, "edit_password": c.EditPassword, "mode": "serve", "endpoint": "api:8080"}); res.IsError {
		t.Errorf("MCP set_view_address with an endpoint: %s", mcpText(res))
	}
	if code, up := upstream("d.example.com"); code != 200 || up != serviceHost("x", "app")+":3000" {
		t.Errorf("d: %d %q", code, up)
	}

	// The file drops api:8080: a domain pointed at it stays and serves
	// nothing; nothing is moved to another service.
	if w := e.call(t, "PUT", "/api/sites/"+edit+"/domains/d.example.com/target", c.EditPassword, map[string]string{"endpoint": "api:8080"}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	if err := ss.SyncContainerEndpoints(c.ID, []string{"app:3000"}); err != nil {
		t.Fatal(err)
	}
	if w := authzFor(t, e, "d.example.com", nil); w.Code != 404 || w.Header().Get(upstreamHeader) != "" {
		t.Errorf("a domain whose port went: %d %q", w.Code, w.Header().Get(upstreamHeader))
	}
	if site, _ := e.st.ByViewID(c.ID); !slices.Contains(site.Meta.CustomDomains, "d.example.com") {
		t.Error("a domain whose port went was detached")
	}

	// Domains are removed like any other.
	if w := e.call(t, "DELETE", "/api/sites/"+edit+"/domains/d.example.com", c.EditPassword, nil); w.Code != 200 {
		t.Errorf("remove on a container site: %d %s", w.Code, w.Body)
	}
}

// Leaving container mode takes the ports' addresses with it; the domains stay
// and serve the files.
func TestLeavingContainerModeDropsAddresses(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, map[string]string{"index.html": "x"})
	edit := editIDFrom(t, c.EditURL)
	if err := e.api.SiteService().SyncContainerEndpoints(c.ID, []string{"app:3000", "api:8080"}); err != nil {
		t.Fatal(err)
	}
	if w := e.call(t, "POST", "/api/sites/"+edit+"/domains", c.EditPassword, map[string]string{"domain": "a.example.com"}); w.Code != 200 {
		t.Fatal(w.Body)
	}
	site, _ := e.st.ByViewID(c.ID)
	var label string
	for _, a := range site.Meta.Addresses {
		if a.Endpoint == "api:8080" {
			label = a.Label
		}
	}
	if w := e.putJSON(t, edit, c.EditPassword, map[string]any{"mode": "webserver"}); w.Code != 200 {
		t.Fatalf("leave: %d %s", w.Code, w.Body)
	}
	site, _ = e.st.ByViewID(c.ID)
	if site.Meta.Addresses != nil || site.Meta.DomainTargets != nil || len(site.Meta.CustomDomains) != 1 {
		t.Errorf("after leaving: %+v %+v %v", site.Meta.Addresses, site.Meta.DomainTargets, site.Meta.CustomDomains)
	}
	if w := authzFor(t, e, label+"."+e.cfg.ViewDomain, nil); w.Code != 404 {
		t.Errorf("a port's address after leaving the mode: %d", w.Code)
	}
	if w := authzFor(t, e, "a.example.com", nil); w.Code != 200 || w.Header().Get(upstreamHeader) != "" {
		t.Errorf("the domain serves the files: %d %q", w.Code, w.Header().Get(upstreamHeader))
	}
}

func TestContainerSiteServiceSeam(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, map[string]string{store.ComposeFile: "services: {}\n"})
	e.createSite(t, nil, nil) // a web site the scan must skip
	ss := e.api.SiteService()

	all, err := ss.ContainerSites()
	if err != nil || len(all) != 1 || all[0].ViewID != c.ID {
		t.Fatalf("ContainerSites = %+v, %v", all, err)
	}
	cs := all[0]
	if !cs.Container || !cs.Enabled || cs.Owner != "acct-1" || string(cs.Compose) != "services: {}\n" || cs.ComposeErr != "" {
		t.Errorf("container site = %+v", cs)
	}

	rel, err := ss.PrepareVolume(c.ID, "db")
	if err != nil || rel != "sites/"+c.ID+"/files/db" {
		t.Errorf("PrepareVolume = %q, %v", rel, err)
	}
	if _, err := ss.ContainerSite("aaaaaaaaaaaaaaaaaaaaaaaaaa"); !errors.Is(err, ext.ErrSiteGone) {
		t.Errorf("gone site: %v", err)
	}

	// Observed state round-trips and leaves the desired half alone.
	st := ext.ContainerState{Status: store.ContainerError, Message: "bad", AppliedHash: "h", AppliedSeq: 3,
		Services: []ext.ContainerService{{Name: "app", Image: "alpine-node-22", Host: "h", Ports: []int{80}}}}
	if err := ss.SetContainerState(c.ID, st); err != nil {
		t.Fatal(err)
	}
	cs, _ = ss.ContainerSite(c.ID)
	if !cs.Enabled || cs.Observed.Status != store.ContainerError || cs.Observed.AppliedSeq != 3 || len(cs.Observed.Services) != 1 {
		t.Errorf("after SetContainerState: %+v", cs)
	}

	// The compose file missing is said, not guessed.
	site, _ := e.st.ByViewID(c.ID)
	e.st.DeleteFile(site, store.ComposeFile)
	cs, _ = ss.ContainerSite(c.ID)
	if cs.Compose != nil || !strings.Contains(cs.ComposeErr, "missing") {
		t.Errorf("no compose: %+v", cs)
	}
}

// The settings name the databases whose restored dump waits. No report of the
// runtime takes the names away, nor does the restart by a new writer of the
// cluster: it has no dump, and its start is told so, once.
func TestANewWriterIsToldOfTheDumpsItLacks(t *testing.T) {
	e := newEnv(t, nil)
	id := containerSiteIn(t, e, func(*store.Meta) {})
	site, err := e.st.ByViewID(id)
	if err != nil {
		t.Fatal(err)
	}
	rep, err := e.st.BeginReplace(site)
	if err != nil {
		t.Fatal(err)
	}
	if err := errors.Join(rep.SaveFile(store.ComposeFile, strings.NewReader("services: {}\n")),
		rep.SaveDump("db.mysql.sql", strings.NewReader("dump")), rep.Commit()); err != nil {
		t.Fatal(err)
	}
	ss := e.api.SiteService()
	dr := ss.(ext.DatabaseRestores)
	if err := ss.SetContainerState(id, ext.ContainerState{Status: store.ContainerStopped, Message: "moves"}); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(e.st.Root(), "db-restore")); err != nil {
		t.Fatal(err)
	}
	if n, err := ss.RestartContainers(); err != nil || n != 1 {
		t.Fatalf("RestartContainers = %d, %v", n, err)
	}
	got, err := dr.PendingDatabases(id)
	if err != nil || len(got) != 1 || got[0].Service != "db" || got[0].Path != "" || got[0].At.IsZero() || !strings.Contains(got[0].Note, "restore the version again") {
		t.Fatalf("PendingDatabases = %+v, %v", got, err)
	}
	if err := dr.ForgetDatabaseNotes(id); err != nil {
		t.Fatal(err)
	}
	if got, err := dr.PendingDatabases(id); err != nil || len(got) != 0 {
		t.Errorf("once it was said: %+v, %v", got, err)
	}
}

// Recording what the runtime observed is not a change to the site: the
// workspace shows updated_at as "Last change", and an app that crashed or was
// restarted by Docker must not look like an edit (2026-11-10).
func TestObservedContainerStateLeavesUpdatedAt(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, map[string]string{store.ComposeFile: "services: {}\n"})
	before, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	st := ext.ContainerState{Status: store.ContainerError, Message: "exited (1)", AppliedHash: "h", AppliedSeq: 1}
	if err := e.api.SiteService().SetContainerState(c.ID, st); err != nil {
		t.Fatal(err)
	}
	after, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if after.Meta.Container == nil || after.Meta.Container.Status != store.ContainerError || after.Meta.Container.ObservedAt == nil {
		t.Fatalf("observed state not recorded: %+v", after.Meta.Container)
	}
	if !after.Meta.UpdatedAt.Equal(before.Meta.UpdatedAt) {
		t.Errorf("recording observed state moved updated_at: %v, was %v", after.Meta.UpdatedAt, before.Meta.UpdatedAt)
	}
}

// The compose file a project last ran with is part of the site's record,
// which is all a cluster's next writer has of it, and outlives the states
// after it. A record from before it was kept answers it too.
func TestTheFileAProjectRanWithIsRecorded(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, map[string]string{store.ComposeFile: "services: {}\n"})
	ss := e.api.SiteService()
	ran := func(when, want string) ext.ContainerState {
		t.Helper()
		cs, err := ss.ContainerSite(c.ID)
		if err != nil {
			t.Fatal(err)
		}
		if cs.Observed.RanHash != want {
			t.Errorf("%s: ran with %q, want %q", when, cs.Observed.RanHash, want)
		}
		return cs.Observed
	}
	ran("a new project", "")

	site, err := e.st.ByViewID(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Now().UTC()
	if err := e.st.UpdateObserved(site, func(m *store.Meta) error {
		m.Container.Status, m.Container.AppliedHash, m.Container.AppliedAt = store.ContainerRunning, "f1", &at
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st := ran("a record from before", "f1")

	// Another file fails: what ran before stays known.
	st.Status, st.AppliedHash = store.ContainerError, "f2"
	if err := ss.SetContainerState(c.ID, st); err != nil {
		t.Fatal(err)
	}
	ran("after another file failed", "f1")
	raw, err := os.ReadFile(filepath.Join(site.Dir(), "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	var m struct {
		Container struct {
			RanHash string `json:"ran_hash"`
		} `json:"container"`
	}
	if err := json.Unmarshal(raw, &m); err != nil || m.Container.RanHash != "f1" {
		t.Errorf("meta.json ran_hash = %q, %v", m.Container.RanHash, err)
	}
}

// Whether a database's history has a gap, and why it has no replica, are part
// of the site's record, which is all a cluster's next writer has of them. No
// API answers them.
func TestWhatIsKnownOfADatabaseIsRecorded(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, map[string]string{store.ComposeFile: "services: {}\n"})
	ss := e.api.SiteService()
	record := func(unbroken bool, reason string) []ext.ContainerService {
		t.Helper()
		st := ext.ContainerState{Status: store.ContainerRunning, Services: []ext.ContainerService{
			{Name: "app", Image: "alpine-node-22"}, {Name: "db", Image: "mysql-8.4", Unbroken: unbroken, NoReplica: reason}}}
		if err := ss.SetContainerState(c.ID, st); err != nil {
			t.Fatal(err)
		}
		cs, err := ss.ContainerSite(c.ID)
		if err != nil || len(cs.Observed.Services) != 2 {
			t.Fatalf("%+v, %v", cs.Observed, err)
		}
		return cs.Observed.Services
	}
	if s := record(true, "not-innodb"); s[0].Unbroken || !s[1].Unbroken || s[0].NoReplica != "" || s[1].NoReplica != "not-innodb" {
		t.Errorf("read back: %+v", s)
	}
	w := e.call(t, "GET", "/api/sites/"+editIDFrom(t, c.EditURL), c.EditPassword, nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "mysql-8.4") || strings.Contains(w.Body.String(), "unbroken") || strings.Contains(w.Body.String(), "not-innodb") {
		t.Errorf("the API answers %d %s", w.Code, w.Body)
	}
	if s := record(false, ""); s[1].Unbroken || s[1].NoReplica != "" {
		t.Errorf("it stays once it is not said again: %+v", s)
	}
}

// proven is a state with a database that came to an orderly stop, and a word
// for the owner.
var proven = ext.ContainerState{Status: store.ContainerStopped, Notes: []string{"events-off"},
	Services: []ext.ContainerService{{Name: "app", Image: "alpine-node-22"}, {Name: "db", Image: "mysql-8.4", Checkpoint: "sha256:c0ffee"}}}

// A database's checkpoint and the notes are part of the site's record, which
// is all a cluster's next writer has of them.
func TestCheckpointSurvivesTheRoundTrip(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, map[string]string{store.ComposeFile: "services: {}\n"})
	ss := e.api.SiteService()
	if err := ss.SetContainerState(c.ID, proven); err != nil {
		t.Fatal(err)
	}
	m := containerMeta(t, e, c.ID).Container
	if len(m.Services) != 2 || m.Services[0].Checkpoint != "" || m.Services[1].Checkpoint != "sha256:c0ffee" || !slices.Equal(m.Notes, proven.Notes) {
		t.Errorf("recorded: %+v", m)
	}
	cs, err := ss.ContainerSite(c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if s := cs.Observed.Services; len(s) != 2 || s[0].Checkpoint != "" || s[1].Checkpoint != "sha256:c0ffee" || !slices.Equal(cs.Observed.Notes, proven.Notes) {
		t.Errorf("read back: %+v", cs.Observed)
	}

	// Recorded without them they are gone.
	st := cs.Observed
	st.Notes, st.Services[1].Checkpoint = nil, ""
	if err := ss.SetContainerState(c.ID, st); err != nil {
		t.Fatal(err)
	}
	if m := containerMeta(t, e, c.ID).Container; m.Notes != nil || m.Services[1].Checkpoint != "" {
		t.Errorf("recorded without: %+v", m)
	}
}

// The checkpoint is between a cluster's nodes. The notes are for the owner,
// on the edit page: MCP clients cache the shape of a site.
func TestCheckpointIsNotInTheAPIAnswer(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, map[string]string{store.ComposeFile: "services: {}\n"})
	edit := editIDFrom(t, c.EditURL)
	answer := func() (string, map[string]any) {
		t.Helper()
		w := e.call(t, "GET", "/api/sites/"+edit, c.EditPassword, nil)
		var p struct {
			Container map[string]any `json:"container"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil || w.Code != 200 {
			t.Fatalf("%d %s, %v", w.Code, w.Body, err)
		}
		return w.Body.String(), p.Container
	}
	if _, p := answer(); p["notes"] != nil {
		t.Errorf("notes of a project without any: %v", p["notes"])
	}
	if err := e.api.SiteService().SetContainerState(c.ID, proven); err != nil {
		t.Fatal(err)
	}
	body, p := answer()
	if notes, _ := p["notes"].([]any); len(notes) != 1 || notes[0] != "events-off" {
		t.Errorf("notes = %v", p["notes"])
	}
	if services, _ := p["services"].([]any); len(services) != 2 {
		t.Errorf("services = %v", p["services"])
	}
	res := mcpCall(t, mcpClient(t, e, nil), "get_site", map[string]any{"edit_id": edit, "edit_password": c.EditPassword})
	if res.IsError || !strings.Contains(mcpText(res), c.ID) {
		t.Fatalf("get_site: %s", mcpText(res))
	}
	for what, text := range map[string]string{"the API": body, "MCP": mcpText(res)} {
		if strings.Contains(text, "checkpoint") || strings.Contains(text, "c0ffee") {
			t.Errorf("%s answers the checkpoint: %s", what, text)
		}
	}
	if strings.Contains(mcpText(res), "events-off") {
		t.Errorf("MCP answers the notes: %s", mcpText(res))
	}
}

// The runtime's way to a site's folders as a whole, and how it hears that a
// site is gone, locked, or no container site any more.
func TestVolumesThroughTheSeam(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	ss := e.api.SiteService()
	copies := "cluster/node/replicas/" + c.ID + "/db"
	holds := func(rel string) bool {
		_, err := os.Lstat(filepath.Join(e.st.Root(), filepath.FromSlash(rel)))
		return err == nil
	}
	in := func(rel string) bool { return holds(rel + "/mysql.ibd") }
	from := filepath.Join(e.st.Root(), filepath.FromSlash(copies), "d-0a1b2c3d")
	if err := errors.Join(os.MkdirAll(from, 0o755), os.WriteFile(filepath.Join(from, "mysql.ibd"), []byte("x"), 0o600)); err != nil {
		t.Fatal(err)
	}
	files := "sites/" + c.ID + "/files/db"
	if err := ss.ReserveVolume(c.ID, "db"); err != nil || !holds(files) || in(files) {
		t.Errorf("ReserveVolume = %v", err)
	}
	if err := ss.CheckVolumeCopy(c.ID, "db", copies+"/d-0a1b2c3d"); err != nil || in(files) || !in(copies+"/d-0a1b2c3d") {
		t.Errorf("CheckVolumeCopy = %v", err)
	}
	if err := ss.ReplaceVolume(c.ID, "db", copies+"/d-0a1b2c3d", copies+"/kept-1"); err != nil || !in(files) || holds(copies+"/d-0a1b2c3d") || holds(copies+"/kept-1") {
		t.Errorf("ReplaceVolume = %v", err)
	}
	if err := ss.ReplaceVolume(c.ID, "db", copies+"/d-0a1b2c3d", copies+"/kept-1"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("ReplaceVolume once more = %v, want fs.ErrNotExist", err)
	}
	if err := ss.CheckVolumeCopy(c.ID, "db", copies+"/d-0a1b2c3d"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("CheckVolumeCopy once more = %v, want fs.ErrNotExist", err)
	}
	if err := ss.TakeVolume(c.ID, "db", copies+"/d-1"); err != nil || holds(files) || !in(copies+"/d-1") {
		t.Errorf("TakeVolume = %v", err)
	}

	each := func(id string, want error) {
		t.Helper()
		dir := "cluster/node/replicas/" + id + "/db"
		for what, err := range map[string]error{
			"CheckVolumeCopy": ss.CheckVolumeCopy(id, "db", dir+"/d-1"),
			"ReplaceVolume":   ss.ReplaceVolume(id, "db", dir+"/d-1", dir+"/kept-1"),
			"ReserveVolume":   ss.ReserveVolume(id, "db"),
			"TakeVolume":      ss.TakeVolume(id, "db", dir+"/d-2"),
		} {
			if !errors.Is(err, want) {
				t.Errorf("%s = %v, want %v", what, err, want)
			}
		}
	}
	each("aaaaaaaaaaaaaaaaaaaaaaaaaa", ext.ErrSiteGone)
	each(e.createSite(t, nil, nil).ID, ext.ErrNotContainerSite)
	if err := ss.SetLock(c.ID, &ext.SiteLock{Reason: "abuse", By: "operator"}); err != nil {
		t.Fatal(err)
	}
	if err := ss.ReplaceVolume(c.ID, "db", copies+"/d-1", copies+"/kept-1"); err != nil || !in(files) {
		t.Errorf("ReplaceVolume of a locked site = %v", err)
	}
	if err := ss.TakeVolume(c.ID, "db", copies+"/d-1"); !errors.Is(err, ext.ErrSiteLocked) || !in(files) {
		t.Errorf("TakeVolume of a locked site = %v", err)
	}
}

func TestDeletingAContainerSiteStopsItFirst(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	if w := e.call(t, "DELETE", "/api/sites/"+editIDFrom(t, c.EditURL), c.EditPassword, nil); w.Code != 200 {
		t.Fatalf("delete: %d", w.Code)
	}
	if len(rt.stopped) != 1 || rt.stopped[0] != c.ID {
		t.Errorf("stopped = %v", rt.stopped)
	}
}

// The operator's per-service limits are desired state: the core writes them,
// the runtime reads them, and recording what was observed leaves them alone.
func TestSetContainerLimitsIsDesiredState(t *testing.T) {
	withContainers(t, &fakeRuntime{})
	e := newEnv(t, nil)
	c := e.createSite(t, map[string]string{"mode": "container"}, map[string]string{store.ComposeFile: "services: {}\n"})
	ss := e.api.SiteService()

	want := map[string]ext.ContainerLimits{"db": {MemoryMB: 1024}, "app": {CPUs: 1, Pids: 512}, "gone": {}}
	if err := ss.SetContainerLimits(c.ID, want); err != nil {
		t.Fatal(err)
	}
	cs, _ := ss.ContainerSite(c.ID)
	if len(cs.Limits) != 2 || cs.Limits["db"] != (ext.ContainerLimits{MemoryMB: 1024}) || cs.Limits["app"] != (ext.ContainerLimits{CPUs: 1, Pids: 512}) {
		t.Fatalf("limits = %+v (an all-zero entry must be dropped)", cs.Limits)
	}

	applied := ext.ContainerLimits{MemoryMB: 1024, CPUs: 0.5, Pids: 256}
	st := ext.ContainerState{Status: store.ContainerRunning, Services: []ext.ContainerService{{Name: "db", Image: "mysql-8.4", Limits: applied}}}
	if err := ss.SetContainerState(c.ID, st); err != nil {
		t.Fatal(err)
	}
	cs, _ = ss.ContainerSite(c.ID)
	if len(cs.Limits) != 2 || cs.Observed.Services[0].Limits != applied {
		t.Errorf("after SetContainerState: limits %+v, observed %+v", cs.Limits, cs.Observed.Services)
	}

	if err := ss.SetContainerLimits(c.ID, nil); err != nil {
		t.Fatal(err)
	}
	cs, _ = ss.ContainerSite(c.ID)
	if len(cs.Limits) != 0 {
		t.Errorf("cleared limits = %+v", cs.Limits)
	}
	site, _ := e.st.ByViewID(c.ID)
	raw, _ := os.ReadFile(filepath.Join(site.Dir(), "meta.json"))
	var m struct {
		Container struct {
			Limits map[string]any `json:"limits"`
		} `json:"container"`
	}
	json.Unmarshal(raw, &m)
	if m.Container.Limits != nil {
		t.Errorf("meta.json container.limits = %v", m.Container.Limits)
	}

	if err := ss.SetContainerLimits("aaaaaaaaaaaaaaaaaaaaaaaaaa", want); !errors.Is(err, ext.ErrSiteGone) {
		t.Errorf("gone site: %v", err)
	}
}

// A container site nobody gave limits writes no limits at all: older sites
// and new ones look the same on disk.
func TestContainerLimitsOmittedWhenUnset(t *testing.T) {
	b, err := json.Marshal(store.ContainerMeta{Enabled: true, Services: []store.ContainerService{{Name: "app", Image: "alpine-node-22"}}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "limits") {
		t.Errorf("unset limits are written: %s", b)
	}
}

// The stats route answers what the runtime last measured, behind the same
// gate as the logs, and never in the site payload (which MCP clients cache).
func TestContainerStatsRoute(t *testing.T) {
	rt := &fakeRuntime{usage: map[string]ext.ContainerUsage{}}
	withContainers(t, rt)
	e := newEnv(t, nil)
	web := e.createSite(t, nil, nil)
	if w := e.call(t, "GET", "/api/sites/"+editIDFrom(t, web.EditURL)+"/containers/stats", web.EditPassword, nil); w.Code != 409 {
		t.Errorf("a web site: %d", w.Code)
	}
	c := e.createSite(t, map[string]string{"mode": "container"}, nil)
	path := "/api/sites/" + editIDFrom(t, c.EditURL) + "/containers/stats"
	if w := e.call(t, "GET", path, "wrong-password", nil); w.Code == 200 {
		t.Error("stats answered a wrong password")
	}

	var body struct {
		SampledAt *string          `json:"sampled_at"`
		Services  []map[string]any `json:"services"`
		Web       map[string]any   `json:"web"`
	}
	w := e.call(t, "GET", path, c.EditPassword, nil)
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.SampledAt != nil || body.Services == nil || len(body.Services) != 0 || body.Web != nil {
		t.Fatalf("nothing measured yet: %d %s", w.Code, w.Body)
	}

	cpu, out := 0.25, 10.0
	at := time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
	rt.usage[c.ID] = ext.ContainerUsage{At: at, Web: &ext.Traffic{In: 1, Out: 2}, Services: []ext.ServiceUsage{
		{Name: "app", MemoryBytes: 100, MemoryLimitBytes: 200, CPU: &cpu, CPULimit: 0.5, Pids: 3, PidsLimit: 256, Out: &out},
	}}
	w = e.call(t, "GET", path, c.EditPassword, nil)
	if w.Code != 200 || w.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("stats: %d %q", w.Code, w.Header().Get("Cache-Control"))
	}
	body.Web = nil
	json.Unmarshal(w.Body.Bytes(), &body)
	s := body.Services[0]
	if *body.SampledAt != "2026-10-25T09:00:00Z" || s["name"] != "app" || s["memory_bytes"] != 100.0 || s["memory_limit_bytes"] != 200.0 ||
		s["cpu"] != 0.25 || s["cpu_limit"] != 0.5 || s["pids"] != 3.0 || s["pids_limit"] != 256.0 || s["in_bps"] != nil || s["out_bps"] != 10.0 ||
		body.Web["in_bps"] != 1.0 || body.Web["out_bps"] != 2.0 {
		t.Errorf("stats = %s", w.Body)
	}
	if _, has := s["in_bps"]; !has {
		t.Error("an unknown rate is left out instead of null")
	}

	// The site payload is unchanged.
	if w := e.call(t, "GET", "/api/sites/"+editIDFrom(t, c.EditURL), c.EditPassword, nil); strings.Contains(w.Body.String(), "memory") || strings.Contains(w.Body.String(), "in_bps") {
		t.Errorf("usage leaked into the site payload: %s", w.Body)
	}
}

// containerSiteIn makes a container site straight in the store, enabled and
// recorded as stopped by a switchover at restart sequence 2, then changed by
// fn. No provider is registered: the restart seam is the core's own and
// works on the community path too.
func containerSiteIn(t *testing.T, e *env, fn func(m *store.Meta)) string {
	t.Helper()
	site, _, err := e.st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.Update(site, func(m *store.Meta) error {
		m.Mode = store.ModeContainer
		m.Container = &store.ContainerMeta{Enabled: true, RestartSeq: 2, AppliedSeq: 2,
			Status: store.ContainerStopped, Message: "the cluster's writer is changing"}
		fn(m)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return site.ViewID
}

// containerMeta is a site's meta.json as it is now.
func containerMeta(t *testing.T, e *env, id string) store.Meta {
	t.Helper()
	site, err := e.st.ByViewID(id)
	if err != nil {
		t.Fatal(err)
	}
	return site.Meta
}

// restarted reports whether the site's project was asked to start again:
// its restart sequence moved past 2, and then it reads starting with no
// message.
func restarted(t *testing.T, e *env, id string) bool {
	t.Helper()
	c := containerMeta(t, e, id).Container
	if c == nil || c.RestartSeq == 2 {
		return false
	}
	if c.RestartSeq != 3 || c.Status != store.ContainerStarting || c.Message != "" {
		t.Errorf("%s: restart_seq %d, status %q, message %q; want 3, starting and none", id, c.RestartSeq, c.Status, c.Message)
	}
	return true
}

// A fresh cluster writer moves the restart sequence of every project that
// should run, once: the runtime re-applies only on a changed (compose,
// restart_seq), and the old writer's suspension kept what was applied. A
// stopped, locked or expired project, and a file site, are left as they are.
func TestRestartContainersBumpsEnabledOnly(t *testing.T) {
	e := newEnv(t, nil)
	enabled := containerSiteIn(t, e, func(*store.Meta) {})
	stopped := containerSiteIn(t, e, func(m *store.Meta) { m.Container.Enabled = false })
	locked := containerSiteIn(t, e, func(m *store.Meta) {
		m.Locked = &store.SiteLock{At: time.Now().UTC(), By: "operator"}
	})
	expired := containerSiteIn(t, e, func(m *store.Meta) {
		past := time.Now().Add(-time.Hour).UTC()
		m.ExpiresAt = &past
	})
	web, _, err := e.st.Create()
	if err != nil {
		t.Fatal(err)
	}
	before := containerMeta(t, e, enabled).UpdatedAt

	n, err := e.api.SiteService().RestartContainers()
	if err != nil || n != 1 {
		t.Fatalf("RestartContainers = %d, %v; want 1, nil", n, err)
	}
	if !restarted(t, e, enabled) {
		t.Error("the enabled project was not asked to start again")
	}
	for name, id := range map[string]string{"stopped": stopped, "locked": locked, "expired": expired} {
		if restarted(t, e, id) {
			t.Errorf("the %s project was asked to start", name)
		}
	}
	if m := containerMeta(t, e, web.ViewID); m.Container != nil {
		t.Errorf("a file site got container state: %+v", m.Container)
	}
	// The restart is the cluster's, not a change to the site: the
	// workspace's "Last change" stays.
	if after := containerMeta(t, e, enabled).UpdatedAt; !after.Equal(before) {
		t.Errorf("updated_at moved from %v to %v", before, after)
	}
}

// An aborted switchover starts again exactly what its pause stopped: the
// named sites, under the same rule, and nothing else. A site that is gone
// is skipped; an empty list moves nothing.
func TestRestartContainerSitesBumpsOnlyThose(t *testing.T) {
	e := newEnv(t, nil)
	paused := containerSiteIn(t, e, func(*store.Meta) {})
	other := containerSiteIn(t, e, func(*store.Meta) {})
	lockedSince := containerSiteIn(t, e, func(m *store.Meta) {
		m.Locked = &store.SiteLock{At: time.Now().UTC(), By: "operator"}
	})
	ss := e.api.SiteService()

	if n, err := ss.RestartContainerSites(nil); err != nil || n != 0 {
		t.Fatalf("an empty list: %d, %v", n, err)
	}
	if restarted(t, e, paused) || restarted(t, e, other) {
		t.Fatal("an empty list moved a project")
	}
	n, err := ss.RestartContainerSites([]string{paused, lockedSince, "aaaaaaaaaaaaaaaaaaaaaaaaaa"})
	if err != nil || n != 1 {
		t.Fatalf("RestartContainerSites = %d, %v; want 1, nil", n, err)
	}
	if !restarted(t, e, paused) {
		t.Error("the paused project was not asked to start again")
	}
	if restarted(t, e, other) {
		t.Error("a project the pause did not stop was asked to start")
	}
	if restarted(t, e, lockedSince) {
		t.Error("a project locked since the pause was asked to start")
	}
}

// With a runtime registered, a project asked to start again is kicked, so
// it does not wait for the next tick.
func TestRestartContainersKicksTheRuntime(t *testing.T) {
	rt := &fakeRuntime{}
	withContainers(t, rt)
	e := newEnv(t, nil)
	a := containerSiteIn(t, e, func(*store.Meta) {})
	b := containerSiteIn(t, e, func(*store.Meta) {})
	if n, err := e.api.SiteService().RestartContainers(); err != nil || n != 2 {
		t.Fatalf("RestartContainers = %d, %v", n, err)
	}
	if n, err := e.api.SiteService().RestartContainerSites([]string{a}); err != nil || n != 1 {
		t.Fatalf("RestartContainerSites = %d, %v", n, err)
	}
	rt.mu.Lock()
	kicked := slices.Clone(rt.kicked)
	rt.mu.Unlock()
	slices.Sort(kicked)
	want := []string{a, a, b}
	slices.Sort(want)
	if !slices.Equal(kicked, want) {
		t.Errorf("kicked = %v, want %v", kicked, want)
	}
}
