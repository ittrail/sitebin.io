//go:build ee

package containers

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	filesA = "sites/" + siteA + "/files"
	// setAside, with a service's name, is what a load of a dump set aside.
	setAside = "sites/" + siteA + "/" + store.DatabaseSwapPrefix
)

// The helper has root's rights over the files of one site and nothing else:
// this is all that stands between it and the host.
func TestTheHelperSeesOneSiteOnly(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", "services:\n  app:\n    image: alpine-node-22\n")
	r.reconcile(t, siteA, true)
	var got *CreateBody
	r.eng.waitHook = func(_ context.Context, c fakeContainer) (int, error) {
		got = &c.body
		return 0, nil
	}
	if err := r.m.Reclaim(context.Background(), siteA, filesA); err != nil {
		t.Fatal(err)
	}
	if got == nil {
		t.Fatal("no helper ran")
	}
	hc := got.HostConfig
	if want := []Mount{{Type: "bind", Source: "/srv/sitebin/data/" + filesA, Target: "/data"}}; !reflect.DeepEqual(hc.Mounts, want) {
		t.Errorf("mounts = %+v, want %+v", hc.Mounts, want)
	}
	if got.Image != "sha256:self" || got.User != "0:0" || !slices.Equal(got.Entrypoint, []string{"sitebin"}) ||
		len(got.Cmd) != 4 || got.Cmd[0] != "reclaim" || got.Cmd[1] != "/data" {
		t.Errorf("it runs %s as %s: %q %q", got.Image, got.User, got.Entrypoint, got.Cmd)
	}
	if hc.NetworkMode != "none" || got.NetworkingConfig != nil || !hc.ReadonlyRootfs || len(got.Env) != 0 ||
		!slices.Equal(hc.CapDrop, []string{"ALL"}) || !slices.Equal(hc.CapAdd, []string{"CHOWN", "DAC_READ_SEARCH"}) ||
		!slices.Contains(hc.SecurityOpt, "no-new-privileges:true") || hc.Memory == 0 || hc.PidsLimit == 0 {
		t.Errorf("it has more than it needs: %+v", hc)
	}
	if got.Labels[labelSite] != siteA || got.Labels[labelManaged] != "true" || got.Labels[labelService] != "" {
		t.Errorf("labels = %v", got.Labels)
	}
	if c := r.eng.containers[helperName(siteA)]; c != nil {
		t.Error("the helper was left behind")
	}
	if c := r.eng.containers["sb-"+siteA+"-app"]; c == nil || c.state != "running" {
		t.Error("the project's own container did not stay as it was")
	}
}

// What a load of a dump set aside lies beside the files, and the helper gets
// that one folder alone.
func TestTheHelperSeesASetAsideDatabaseAlone(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", "services:\n  app:\n    image: alpine-node-22\n")
	var got []Mount
	r.eng.waitHook = func(_ context.Context, c fakeContainer) (int, error) {
		got = append(got, c.body.HostConfig.Mounts...)
		return 0, nil
	}
	for _, service := range []string{"db", "my-db-2"} {
		if got = nil; r.m.Reclaim(context.Background(), siteA, setAside+service) != nil {
			t.Errorf("%s: refused", service)
		}
		if want := []Mount{{Type: "bind", Source: "/srv/sitebin/data/" + setAside + service, Target: "/data"}}; !reflect.DeepEqual(got, want) {
			t.Errorf("%s: mounts = %+v, want %+v", service, got, want)
		}
	}
}

func TestAHelperThatFails(t *testing.T) {
	r := newRig(t)
	gone := func(why string) {
		t.Helper()
		if c := r.eng.containers[helperName(siteA)]; c != nil {
			t.Errorf("%s: the helper was left behind", why)
		}
	}
	r.eng.waitHook = func(context.Context, fakeContainer) (int, error) { return 1, nil }
	if err := r.m.Reclaim(context.Background(), siteA, filesA); err == nil || !strings.Contains(err.Error(), "log of ") {
		t.Errorf("a helper that ended with 1 = %v, want what it said", err)
	}
	gone("it ended with 1")

	// One a crash left behind is in nobody's way.
	if _, err := r.eng.ContainerCreate(context.Background(), helperName(siteA), CreateBody{}); err != nil {
		t.Fatal(err)
	}
	r.eng.waitHook = nil
	if err := r.m.Reclaim(context.Background(), siteA, filesA); err != nil {
		t.Errorf("with one left by a crash = %v", err)
	}

	// Stopping the site ends it, and nothing starts while the node may not.
	r.eng.waitHook = func(ctx context.Context, _ fakeContainer) (int, error) {
		go r.m.Stop(siteA)
		<-ctx.Done()
		return 0, ctx.Err()
	}
	if err := r.m.Reclaim(context.Background(), siteA, filesA); !errors.Is(err, context.Canceled) {
		t.Errorf("after Stop = %v, want canceled", err)
	}
	gone("it was stopped")
	r.eng.waitHook = nil
	if err := r.m.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := r.eng.created
	if err := r.m.Reclaim(context.Background(), siteA, filesA); err == nil || r.eng.created != before {
		t.Errorf("suspended = %v, want refused before anything is made", err)
	}
}

// Whatever a caller hands over, the helper gets the files of a site, not the
// folder they are all in.
func TestTheHelperGetsNoOtherFolder(t *testing.T) {
	r := newRig(t)
	for id, files := range map[string]string{siteA: "", siteB: filesA, "": "sites//files", "..": "sites/../files", "x": "sites/x/files"} {
		if err := r.m.Reclaim(context.Background(), id, files); err == nil {
			t.Errorf("Reclaim(%q, %q) was done", id, files)
		}
	}
	for _, files := range []string{"sites/" + siteA, "sites", ".", "sites/" + siteA + "/files/..", "/" + filesA, filesA + "/app",
		"sites/" + siteA + "/meta.json", "sites/" + siteA + "/git",
		setAside, setAside + "db/old", setAside + "db/../..", setAside + "..", setAside + "db/", setAside + "DB", setAside + "db\n",
		"sites/" + siteB + "/.replace-db-db", "sites/" + siteA + "/.replace-commit-db"} {
		if err := r.m.Reclaim(context.Background(), siteA, files); err == nil {
			t.Errorf("Reclaim(%q) was done", files)
		}
	}
	if r.eng.created != 0 {
		t.Errorf("%d containers were made", r.eng.created)
	}
}

// The scan that clears away what belongs to no running project leaves a
// working helper alone, and takes one that nobody waits for.
func TestTheScanLeavesAWorkingHelper(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.eng.waitHook = func(helper context.Context, _ fakeContainer) (int, error) {
		scanned := make(chan struct{})
		go func() { r.m.fullScan(ctx); close(scanned) }()
		select {
		case <-helper.Done():
			return 0, helper.Err()
		case <-scanned:
			return 0, nil
		}
	}
	if err := r.m.Reclaim(ctx, siteA, filesA); err != nil {
		t.Errorf("Reclaim = %v", err)
	}
	if _, err := r.eng.ContainerCreate(ctx, helperName(siteA), CreateBody{Labels: r.m.objectLabels(siteA)}); err != nil {
		t.Fatal(err)
	}
	r.m.fullScan(ctx)
	if r.eng.containers[helperName(siteA)] != nil {
		t.Error("one that a crash left is still there")
	}
}

// A project whose volume has a folder of root's from an earlier start gets it
// back with its next one.
func TestAStartTakesBackWhatTheEngineMade(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", "services:\n  app:\n    image: alpine-node-22\n    volumes: ['app:/app', 'data:/app/var/data', 'more:/app/var/more']\n")
	given := 0
	r.sites.mountPointErr = func(string) error {
		if given == 0 {
			return store.ErrReadOnly
		}
		return nil
	}
	r.eng.waitHook = func(_ context.Context, c fakeContainer) (int, error) {
		given++
		if src := c.body.HostConfig.Mounts[0].Source; src != "/srv/sitebin/data/"+filesA {
			t.Errorf("the helper got %s", src)
		}
		return 0, nil
	}
	r.reconcile(t, siteA, true)
	if given != 1 {
		t.Errorf("%d helpers, want one", given)
	}
	if got, want := strings.Join(r.sites.mountPoints, "; "), "app var/data; app var/data; app var/more"; got != want {
		t.Errorf("asked for %q, want %q", got, want)
	}

	// One that cannot help does not keep the project from starting, and is
	// asked once a start.
	r.sites.mountPointErr = func(string) error { return store.ErrReadOnly }
	given = 0
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	if c := r.eng.containers["sb-"+siteA+"-app"]; given != 1 || c == nil || c.state != "running" {
		t.Errorf("%d helpers, the project's container is %+v", given, c)
	}
}

func TestContainerWait(t *testing.T) {
	answer := `{"StatusCode":3}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/"+apiVersion+"/containers/x/wait" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		w.Write([]byte(answer))
	}))
	defer srv.Close()
	c, err := NewClient(strings.Replace(srv.URL, "http://", "tcp://", 1))
	if err != nil {
		t.Fatal(err)
	}
	if code, err := c.ContainerWait(context.Background(), "x"); err != nil || code != 3 {
		t.Errorf("= %d, %v", code, err)
	}
	answer = `{"StatusCode":0,"Error":{"Message":"gone"}}`
	if _, err := c.ContainerWait(context.Background(), "x"); err == nil {
		t.Error("the Engine's own error was not passed on")
	}
}

func TestReclaimCommandArguments(t *testing.T) {
	var out bytes.Buffer
	run := func(args ...string) error {
		return ReclaimCommand().Run(context.Background(), ext.CommandEnv{Stdout: &out}, args)
	}
	for _, args := range [][]string{nil, {"/data"}, {"data", "1000", "1000"}, {"/data", "0", "0"}, {"/data", "-1", "1"}, {"/data", "x", "1"}, {"/data", "1", "1", "1"}} {
		if err := run(args...); !errors.Is(err, ext.ErrUsage) {
			t.Errorf("%q = %v, want the usage", args, err)
		}
	}
}

// A helper that ran while a scan listed the containers is none of the
// project's, which is not created again for it.
func TestAHelperInAListChangesNothing(t *testing.T) {
	r, _ := newQuotaRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	list, err := r.m.siteContainers(context.Background(), siteA)
	if err != nil {
		t.Fatal(err)
	}
	list = append(list, ContainerSummary{ID: "helper", Names: []string{"/" + helperName(siteA)}, State: "running", Labels: r.m.objectLabels(siteA)})
	r.m.refresh(context.Background(), r.sites.get(siteA), list)
	if len(r.m.renewals) != 0 {
		t.Errorf("queued: %v", r.m.renewals)
	}
}
