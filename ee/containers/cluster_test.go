//go:build ee

package containers

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Containers in cluster mode: every object
// carries its node's label, a node acts only on its own objects, only the
// writer runs projects, a switchover suspends them, and followers pull their
// images ahead.

const (
	siteY = "yyyyyyyyyyyyyyyyyyyyyyyyyy"
	siteZ = "zzzzzzzzzzzzzzzzzzzzzzzzzz"
)

// waitFor is the generous bound a test waits for an event.
const waitFor = 30 * time.Second

// newClusterRig is a rig on the cluster node `node`; w, when set, answers
// whether it is the writer.
func newClusterRig(t *testing.T, node string, w *atomic.Bool) *rig {
	t.Helper()
	r := newRigCfg(t, func(c *Config) {
		c.Node = node
		if w != nil {
			c.Writer = w.Load
		}
	})
	r.m.dataDir = t.TempDir() // a node has one, where it looks for what it knows of databases
	return r
}

// objLabels are the labels of one of Sitebin's objects; service and node
// are left out when "".
func objLabels(site, service, node string) map[string]string {
	l := map[string]string{labelManaged: "true", labelSite: site}
	if service != "" {
		l[labelService] = service
	}
	if node != "" {
		l[labelNode] = node
	}
	return l
}

func (f *fakeEngine) put(name string, labels map[string]string, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seq++
	f.containers[name] = &fakeContainer{id: "x" + name, name: name, state: state, body: CreateBody{Labels: labels}}
}

func (f *fakeEngine) putNet(name string, labels map[string]string, attached ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.networks[name] = labels
	f.attached[name] = attached
}

func (f *fakeEngine) has(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.containers[name]
	return ok
}

func (f *fakeEngine) hasNet(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.networks[name]
	return ok
}

func (f *fakeEngine) createdCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.created
}

// siteObjects are the names of the site's containers and networks.
func (f *fakeEngine) siteObjects(site string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for n, c := range f.containers {
		if c.body.Labels[labelSite] == site {
			out = append(out, n)
		}
	}
	for n, l := range f.networks {
		if l[labelSite] == site {
			out = append(out, n)
		}
	}
	sort.Strings(out)
	return out
}

// ---- the label ----

func TestNodeLabelOnEveryObject(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed.Status; st != store.ContainerRunning {
		t.Fatalf("not running: %s", st)
	}
	if len(r.eng.containers) != 2 || len(r.eng.networks) != 2 {
		t.Fatalf("objects: %d containers, networks %v", len(r.eng.containers), r.eng.networks)
	}
	for n, c := range r.eng.containers {
		if c.body.Labels[labelNode] != "node-a" || c.body.Labels[labelManaged] != "true" || c.body.Labels[labelSite] != siteA || c.body.Labels[labelService] == "" {
			t.Errorf("container %s labels = %v", n, c.body.Labels)
		}
	}
	for n, l := range r.eng.networks {
		if l[labelNode] != "node-a" || l[labelManaged] != "true" || l[labelSite] != siteA {
			t.Errorf("network %s labels = %v", n, l)
		}
	}
}

// dbGolden is the example's db container as a single instance creates it,
// taken from the code before cluster mode: a single instance's create body
// must stay byte for byte what it was, but for labelVolumes.
const dbGolden = `{"Image":"mysql@sha256:0744ee5ef89ce6ccfa13de3e579fe6b9e27f93dd70da9c06d2c908b1b193fb8d","Hostname":"db","User":"1000:1000","Env":["MYSQL_ROOT_PASSWORD=rootpassword","MYSQL_DATABASE=appdb","MYSQL_USER=appuser","MYSQL_PASSWORD=apppassword"],"Cmd":["mysqld","--performance-schema=OFF","--innodb-buffer-pool-size=128M","--secure-file-priv=NULL"],"WorkingDir":"/var/lib/mysql","Labels":{"io.sitebin.managed":"true","io.sitebin.service":"db","io.sitebin.site":"aaaaaaaaaaaaaaaaaaaaaaaaaa","io.sitebin.volumes":"checked"},"HostConfig":{"Memory":536870912,"MemorySwap":536870912,"NanoCpus":500000000,"PidsLimit":256,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges:true"],"ReadonlyRootfs":true,"Tmpfs":{"/tmp":"rw,nosuid,nodev,size=64m,mode=1777","/var/run/mysqld":"rw,nosuid,nodev,size=1m,mode=1777"},"Mounts":[{"Type":"bind","Source":"/srv/sitebin/data/sites/aaaaaaaaaaaaaaaaaaaaaaaaaa/files/sitebin-rootfolder-2","Target":"/var/lib/mysql"}],"RestartPolicy":{"Name":"unless-stopped"},"LogConfig":{"Type":"json-file","Config":{"max-file":"2","max-size":"10m"}},"NetworkMode":"sb-aaaaaaaaaaaaaaaaaaaaaaaaaa","Init":true},"NetworkingConfig":{"EndpointsConfig":{"sb-aaaaaaaaaaaaaaaaaaaaaaaaaa":{"Aliases":["db"]}}}}`

func TestNoNodeLabelOnASingleInstance(t *testing.T) {
	r := newRig(t)
	r.m.uid, r.m.gid = 1000, 1000
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	for n, c := range r.eng.containers {
		if _, ok := c.body.Labels[labelNode]; ok {
			t.Errorf("container %s has a node label: %v", n, c.body.Labels)
		}
	}
	for n, l := range r.eng.networks {
		if !sameLabels(l, objLabels(siteA, "", "")) {
			t.Errorf("network %s labels = %v", n, l)
		}
	}
	b, err := json.Marshal(r.eng.containers["sb-"+siteA+"-db"].body)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != dbGolden {
		t.Errorf("a single instance's create body changed:\n got %s\nwant %s", b, dbGolden)
	}
}

func sameLabels(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// ---- own objects ----

func TestFullScanLeavesOtherNodesObjects(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	// Another node's: a container of the same site, and an orphan's
	// container and network.
	r.eng.put("sb-"+siteA+"-web", objLabels(siteA, "web", "node-b"), "running")
	r.eng.put("sb-"+siteZ+"-app", objLabels(siteZ, "app", "node-b"), "running")
	r.eng.putNet("sb-"+siteZ, objLabels(siteZ, "", "node-b"))
	// No node's: own, and an orphan.
	r.eng.put("sb-"+siteY+"-app", objLabels(siteY, "app", ""), "running")
	r.eng.putNet("sb-"+siteY, objLabels(siteY, "", ""))
	// Not Sitebin's at all.
	r.eng.put("postgres", map[string]string{"com.example.app": "db"}, "running")

	r.eng.resetLists()
	r.m.fullScan(context.Background())
	for _, n := range []string{"sb-" + siteA + "-web", "sb-" + siteZ + "-app", "sb-" + siteA + "-app", "sb-" + siteA + "-db", "postgres"} {
		if !r.eng.has(n) {
			t.Errorf("the scan removed %s", n)
		}
	}
	if !r.eng.hasNet("sb-" + siteZ) {
		t.Error("the scan removed another node's network")
	}
	// The scan's own filters, not only the removal's: another node's site
	// is never torn down, so its objects are never even listed.
	if r.eng.listedSite(siteZ) {
		t.Error("the scan tried to tear down a site that has only another node's objects")
	}
	if r.eng.has("sb-"+siteY+"-app") || r.eng.hasNet("sb-"+siteY) {
		t.Errorf("an unlabelled orphan is this node's and was kept: %v", r.eng.siteObjects(siteY))
	}
	if cs := r.sites.get(siteA); cs.Observed.Status != store.ContainerRunning || len(cs.Observed.Services) != 2 {
		t.Errorf("site A after the scan: %+v", cs.Observed)
	}

	// Never counted: the sampler measures this node's containers only.
	r.m.sample(context.Background())
	r.m.usage.mu.Lock()
	var web, app bool
	if s := r.m.usage.sites[siteA]; s != nil {
		_, web = s.services["web"]
		_, app = s.services["app"]
	}
	r.m.usage.mu.Unlock()
	if web || !app {
		t.Errorf("sampled services of A: web %v app %v", web, app)
	}

	// A stopped: its own objects go, another node's container of it stays.
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
	r.m.fullScan(context.Background())
	if got := r.eng.siteObjects(siteA); !slices.Equal(got, []string{"sb-" + siteA + "-web"}) {
		t.Errorf("site A's objects after it stopped = %v", got)
	}
	// Teardown leaves another node's network of the site.
	r.eng.putNet(networkName(siteA), objLabels(siteA, "", "node-b"))
	if err := r.m.Stop(siteA); err != nil {
		t.Fatal(err)
	}
	if !r.eng.hasNet(networkName(siteA)) {
		t.Error("Stop removed another node's network")
	}
}

// A single instance labels nothing, so every one of Sitebin's objects is its
// own, whatever node label it may carry: as before cluster mode.
func TestSingleInstanceOwnsEveryManagedObject(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.eng.put("sb-"+siteZ+"-app", objLabels(siteZ, "app", "node-b"), "running")
	r.eng.putNet("sb-"+siteZ, objLabels(siteZ, "", "node-b"))
	r.m.fullScan(context.Background())
	if got := r.eng.siteObjects(siteZ); len(got) != 0 {
		t.Errorf("a single instance kept an orphan: %v", got)
	}
	if !r.eng.has("sb-" + siteA + "-app") {
		t.Error("the scan removed a wanted container")
	}
}

// ---- the writer ----

func TestWriterGateBeforeEveryApply(t *testing.T) {
	var w atomic.Bool
	r := newClusterRig(t, "node-a", &w)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if n := r.eng.createdCount(); n != 0 {
		t.Fatalf("a follower created %d containers", n)
	}
	if st := r.sites.get(siteA).Observed; st.Status != "" || st.Message != "" {
		t.Errorf("a follower recorded a state: %+v", st)
	}
	if !r.m.retryAt[siteA].IsZero() {
		t.Error("a follower's gate left a back-off")
	}
	// The apply itself asks, whoever calls it.
	cs := r.sites.get(siteA)
	r.m.apply(context.Background(), cs, composeHash(cs))
	if n := r.eng.createdCount(); n != 0 {
		t.Fatalf("an apply on a follower created %d containers", n)
	}

	w.Store(true)
	r.reconcile(t, siteA, false) // not kicked: nothing held it back
	if st := r.sites.get(siteA).Observed.Status; st != store.ContainerRunning || r.eng.createdCount() != 2 {
		t.Fatalf("the writer did not start the project: %s, %d created", st, r.eng.createdCount())
	}

	// A container that vanished is not recreated while this node is not the
	// writer, and is once it is again.
	r.eng.mu.Lock()
	delete(r.eng.containers, "sb-"+siteA+"-app")
	r.eng.mu.Unlock()
	w.Store(false)
	r.m.fullScan(context.Background())
	if r.eng.has("sb-" + siteA + "-app") {
		t.Error("a node that is not the writer recreated a container")
	}
	w.Store(true)
	r.m.fullScan(context.Background())
	if !r.eng.has("sb-" + siteA + "-app") {
		t.Error("the writer did not recreate the vanished container")
	}
}

// Run waits until this node is the writer before it starts anything.
func TestRunWaitsForTheWriter(t *testing.T) {
	var w atomic.Bool
	r := newClusterRig(t, "node-a", &w)
	r.sites.add(siteA, "acct", example)
	oldTick := tickEvery
	tickEvery = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.m.Run(ctx) }()
	defer func() {
		cancel()
		<-done
		tickEvery = oldTick
	}()

	time.Sleep(300 * time.Millisecond)
	if n := r.eng.createdCount(); n != 0 {
		t.Fatalf("Run started %d containers on a follower", n)
	}
	w.Store(true)
	deadline := time.Now().Add(waitFor)
	for r.sites.get(siteA).Observed.Status != store.ContainerRunning {
		if time.Now().After(deadline) {
			t.Fatalf("the project did not start once the node was the writer: %+v", r.sites.get(siteA).Observed)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ---- suspend ----

func TestSuspendTearsDownAndReportsStopped(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.add(siteB, "acct", example)
	r.reconcile(t, siteB, true)
	before := map[string]ext.ContainerState{siteA: r.sites.get(siteA).Observed, siteB: r.sites.get(siteB).Observed}
	for id, st := range before {
		if st.Status != store.ContainerRunning {
			t.Fatalf("%s not running: %+v", id, st)
		}
	}
	r.eng.put("sb-"+siteA+"-web", objLabels(siteA, "web", "node-b"), "running")
	// A site with only another node's objects, and a container that is not
	// Sitebin's.
	r.eng.put("sb-"+siteZ+"-app", objLabels(siteZ, "app", "node-b"), "running")
	r.eng.putNet("sb-"+siteZ, objLabels(siteZ, "", "node-b"))
	r.eng.put("postgres", map[string]string{"com.example.app": "db"}, "running")
	r.eng.resetLists()
	// The state is reported before the project is torn down.
	var mu sync.Mutex
	reportedWhileUp := map[string]bool{}
	r.sites.onSet = func(id string, st ext.ContainerState) {
		if st.Message == suspendMessage {
			up := r.eng.has("sb-" + id + "-app")
			mu.Lock()
			reportedWhileUp[id] = up
			mu.Unlock()
		}
	}

	if err := r.m.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.sites.onSet = nil
	for _, id := range []string{siteA, siteB} {
		st := r.sites.get(id).Observed
		if st.Status != store.ContainerStopped || st.Message != suspendMessage {
			t.Errorf("%s: %+v", id, st)
		}
		if st.AppliedHash != before[id].AppliedHash || st.AppliedSeq != before[id].AppliedSeq {
			t.Errorf("%s: Suspend changed what was applied: %+v", id, st)
		}
		if !reportedWhileUp[id] {
			t.Errorf("%s was not reported stopped before it was torn down", id)
		}
	}
	if got := r.eng.siteObjects(siteA); !slices.Equal(got, []string{"sb-" + siteA + "-web"}) {
		t.Errorf("site A's objects after Suspend = %v", got)
	}
	if got := r.eng.siteObjects(siteB); len(got) != 0 {
		t.Errorf("site B's objects after Suspend = %v", got)
	}
	if got := r.eng.siteObjects(siteZ); len(got) != 2 || !r.eng.has("postgres") {
		t.Errorf("Suspend removed another node's or a foreign object: Z %v", got)
	}
	if r.eng.listedSite(siteZ) {
		t.Error("Suspend tried to stop a site that has only another node's objects")
	}
	if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA, siteB}) {
		t.Errorf("SuspendedSites = %v", got)
	}

	// No apply while suspended: not a restart, not a kick, not a scan.
	created := r.eng.createdCount()
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	r.m.fullScan(context.Background())
	if n := r.eng.createdCount(); n != created {
		t.Errorf("a suspended manager created %d containers", n-created)
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || st.Message != suspendMessage {
		t.Errorf("a suspended manager changed a state: %+v", st)
	}
}

func TestSuspendCancelsARunningApply(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	var once sync.Once
	started := make(chan struct{})
	r.eng.pullHook = func(ctx context.Context, _ string) error {
		once.Do(func() { close(started) })
		<-ctx.Done()
		return ctx.Err()
	}
	r.sites.add(siteA, "acct", example)
	done := make(chan struct{})
	go func() { defer close(done); r.m.reconcileID(context.Background(), siteA, true) }()
	select {
	case <-started:
	case <-time.After(waitFor):
		t.Fatal("the apply never pulled")
	}
	ctx, cancel := context.WithTimeout(context.Background(), waitFor)
	defer cancel()
	if err := r.m.Suspend(ctx); err != nil {
		t.Fatal(err)
	}
	// The cancelled apply was awaited: it held the site's lock, which
	// Suspend took.
	r.m.mu.Lock()
	running := len(r.m.cancels)
	r.m.mu.Unlock()
	if running != 0 {
		t.Errorf("Suspend returned with %d applies running", running)
	}
	select {
	case <-done:
	case <-time.After(waitFor):
		t.Fatal("the cancelled apply never returned")
	}
	if got := r.eng.siteObjects(siteA); len(got) != 0 {
		t.Errorf("objects after Suspend = %v", got)
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || st.Message != suspendMessage {
		t.Errorf("state = %+v", st)
	}
	// A project that was starting is one Suspend stopped.
	if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA}) {
		t.Errorf("SuspendedSites = %v", got)
	}
}

// suspendWithin runs Suspend with a deadline of d and fails the test unless
// it returns within d and a margin: every wait in Suspend honours its
// context.
func suspendWithin(t *testing.T, m *Manager, d time.Duration) error {
	t.Helper()
	const margin = 5 * time.Second
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	out := make(chan error, 1)
	start := time.Now()
	go func() { out <- m.Suspend(ctx) }()
	select {
	case err := <-out:
		if el := time.Since(start); el > d+margin {
			t.Errorf("Suspend took %v with a deadline of %v", el, d)
		}
		return err
	case <-time.After(d + margin):
		t.Fatalf("Suspend did not return within its deadline of %v and a margin of %v", d, margin)
		return nil
	}
}

// A start that will not end, deaf to its cancellation, holds its site: Suspend
// gives that project up when its context ends and names it, and stops the
// others. The switchover then aborts; nothing is half done unsaid.
func TestSuspendNamesAProjectWhoseStartDoesNotEnd(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteB, "acct", example)
	r.reconcile(t, siteB, true)
	var once sync.Once
	started, release := make(chan struct{}), make(chan struct{})
	r.eng.mu.Lock()
	r.eng.pullHook = func(context.Context, string) error {
		once.Do(func() { close(started) })
		<-release // deaf to its context
		return nil
	}
	r.eng.mu.Unlock()
	r.sites.add(siteA, "acct", "services:\n  web:\n    image: alpine-dotnet-10\n")
	done := make(chan struct{})
	go func() { defer close(done); r.m.reconcileID(context.Background(), siteA, true) }()
	defer func() {
		close(release)
		<-done
	}()
	select {
	case <-started:
	case <-time.After(waitFor):
		t.Fatal("the apply never pulled")
	}
	err := suspendWithin(t, r.m, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), siteA) || strings.Contains(err.Error(), siteB) || !strings.Contains(err.Error(), "could not be stopped") {
		t.Fatalf("Suspend = %v", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Suspend's error does not say its time ran out: %v", err)
	}
	if st := r.sites.get(siteB).Observed; st.Status != store.ContainerStopped || st.Message != suspendMessage {
		t.Errorf("B = %+v", st)
	}
	if got := r.eng.siteObjects(siteB); len(got) != 0 {
		t.Errorf("B's objects = %v", got)
	}
	if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteB}) {
		t.Errorf("SuspendedSites = %v", got)
	}
}

// A site's lock held past Suspend's deadline, here by the teardown of a
// deleted site whose container will not go: Suspend names that site and
// returns in time, and stops the others.
func TestSuspendHonoursItsDeadlineOnABusySite(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.add(siteY, "acct", example)
	r.reconcile(t, siteY, true)
	r.sites.remove(siteY)
	var once sync.Once
	held, release := make(chan struct{}), make(chan struct{})
	r.eng.mu.Lock()
	r.eng.removeHook = func(_ context.Context, name string) error {
		if strings.Contains(name, siteY) {
			once.Do(func() { close(held) })
			<-release // a stop that never finishes, deaf to its context
		}
		return nil
	}
	r.eng.mu.Unlock()
	done := make(chan struct{})
	go func() { defer close(done); r.m.reconcileID(context.Background(), siteY, false) }()
	defer func() {
		close(release)
		<-done
	}()
	select {
	case <-held:
	case <-time.After(waitFor):
		t.Fatal("the deleted site's teardown never began")
	}
	err := suspendWithin(t, r.m, 200*time.Millisecond)
	if err == nil || !strings.Contains(err.Error(), siteY) || strings.Contains(err.Error(), siteA) || !strings.Contains(err.Error(), "could not be stopped") {
		t.Fatalf("Suspend = %v", err)
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || st.Message != suspendMessage {
		t.Errorf("A = %+v", st)
	}
	if got := r.eng.siteObjects(siteA); len(got) != 0 {
		t.Errorf("A's objects = %v", got)
	}
	if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA}) {
		t.Errorf("SuspendedSites = %v", got)
	}
}

// Suspend stops only the projects that run or are starting. One in error,
// held for its plan or its storage, or never started keeps its state and
// its reason, and is not one Suspend stopped; what is left of one on the
// Engine still goes, because nothing of this node's may run on.
func TestSuspendLeavesProjectsThatDoNotRun(t *testing.T) {
	const (
		siteC = "cccccccccccccccccccccccccc"
		siteD = "dddddddddddddddddddddddddd"
		siteE = "eeeeeeeeeeeeeeeeeeeeeeeeee"
	)
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	// B: in error, with a container a failed teardown left.
	r.sites.add(siteB, "acct", "services:\n  web:\n    image: nginx\n")
	r.reconcile(t, siteB, true)
	r.eng.put("sb-"+siteB+"-web", objLabels(siteB, "web", "node-a"), "running")
	// C: held for its storage.
	r.sites.add(siteC, "acct", example)
	r.reconcile(t, siteC, true)
	r.sites.mu.Lock()
	r.sites.bytes[siteC] = 2 << 30
	r.sites.mu.Unlock()
	r.m.enforceStorage(context.Background())
	// E: held for its plan.
	r.mu.Lock()
	r.caps["small"] = 2
	r.mu.Unlock()
	r.sites.add(siteE, "small", example)
	r.reconcile(t, siteE, true)
	r.mu.Lock()
	r.caps["small"] = 1
	r.mu.Unlock()
	r.m.enforcePlans(context.Background())
	// D: never started.
	r.sites.add(siteD, "acct", example)

	before := map[string]ext.ContainerState{}
	for id, want := range map[string]string{siteB: store.ContainerError, siteC: store.ContainerStopped, siteD: "", siteE: store.ContainerStopped} {
		st := r.sites.get(id).Observed
		if st.Status != want || (want != "" && st.Message == "") {
			t.Fatalf("%s before Suspend: %+v", id, st)
		}
		before[id] = st
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Fatalf("A before Suspend: %+v", st)
	}

	if err := r.m.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || st.Message != suspendMessage {
		t.Errorf("A = %+v", st)
	}
	for id, was := range before {
		if st := r.sites.get(id).Observed; !reflect.DeepEqual(st, was) {
			t.Errorf("Suspend changed %s's state: %+v, was %+v", id, st, was)
		}
	}
	if r.eng.has("sb-" + siteB + "-web") {
		t.Error("a container of this node's was left running")
	}
	if got := r.m.SuspendedSites(); !slices.Equal(got, []string{siteA}) {
		t.Errorf("SuspendedSites = %v", got)
	}
	r.m.Unsuspend()
	if got := r.m.SuspendedSites(); len(got) != 0 {
		t.Errorf("SuspendedSites after Unsuspend = %v", got)
	}
}

// Suspend stops projects side by side, at most suspendParallel at once:
// each removal waits here until four are under way.
func TestSuspendStopsAtMostFourProjectsAtOnce(t *testing.T) {
	ids := []string{siteA, siteB, siteY, siteZ, "cccccccccccccccccccccccccc", "dddddddddddddddddddddddddd"}
	r := newClusterRig(t, "node-a", nil)
	for _, id := range ids {
		r.sites.add(id, "acct", example)
		r.reconcile(t, id, true)
	}
	var (
		mu             sync.Mutex
		inFlight, peak int
		four           = make(chan struct{})
		fourOnce       sync.Once
	)
	r.eng.mu.Lock()
	r.eng.removeHook = func(context.Context, string) error {
		mu.Lock()
		inFlight++
		peak = max(peak, inFlight)
		if inFlight >= suspendParallel {
			fourOnce.Do(func() { close(four) })
		}
		mu.Unlock()
		select {
		case <-four:
			// Long enough for a fifth to arrive, were there no bound.
			time.Sleep(100 * time.Millisecond)
		case <-time.After(2 * time.Second):
		}
		mu.Lock()
		inFlight--
		mu.Unlock()
		return nil
	}
	r.eng.mu.Unlock()
	if err := r.m.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	if peak != suspendParallel {
		t.Errorf("at most %d projects were stopped at once, want %d", peak, suspendParallel)
	}
	if got := r.m.SuspendedSites(); len(got) != len(ids) {
		t.Errorf("SuspendedSites = %v", got)
	}
	for _, id := range ids {
		if got := r.eng.siteObjects(id); len(got) != 0 {
			t.Errorf("%s's objects = %v", id, got)
		}
	}
}

func TestSuspendReportsWhatItCouldNotStop(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.add(siteB, "acct", example)
	r.reconcile(t, siteB, true)
	beforeB := r.sites.get(siteB).Observed
	r.eng.mu.Lock()
	r.eng.removeErr["sb-"+siteB+"-app"] = errors.New("device or resource busy")
	r.eng.removeHook = func(_ context.Context, name string) error {
		if strings.Contains(name, siteB) { // A is under way before B fails
			for until := time.Now().Add(waitFor); r.sites.get(siteA).Observed.Message != suspendMessage && time.Now().Before(until); {
				time.Sleep(time.Millisecond)
			}
		}
		return nil
	}
	r.eng.mu.Unlock()

	err := r.m.Suspend(context.Background())
	if err == nil || !strings.Contains(err.Error(), siteB) || strings.Contains(err.Error(), siteA) || !strings.Contains(err.Error(), "device or resource busy") {
		t.Fatalf("Suspend = %v", err)
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || st.Message != suspendMessage {
		t.Errorf("A = %+v", st)
	}
	if got := r.eng.siteObjects(siteA); len(got) != 0 {
		t.Errorf("A's objects = %v", got)
	}
	// B could not be stopped: its state is what it was.
	if st := r.sites.get(siteB).Observed; st.Status != beforeB.Status || st.Message != beforeB.Message || st.AppliedHash != beforeB.AppliedHash {
		t.Errorf("B = %+v, was %+v", st, beforeB)
	}
	if !r.eng.has("sb-" + siteB + "-app") {
		t.Error("the container that could not be removed is gone")
	}
}

// A project whose containers are gone is stopped, even when a network of it
// cannot be removed: that is no reason to abort the switchover.
func TestSuspendLeavesANetworkItCannotRemove(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.eng.mu.Lock()
	r.eng.attached[networkName(siteA)] = append(r.eng.attached[networkName(siteA)], "someone-else")
	r.eng.mu.Unlock()
	if err := r.m.Suspend(context.Background()); err != nil {
		t.Fatalf("Suspend = %v", err)
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || st.Message != suspendMessage {
		t.Errorf("A = %+v", st)
	}
	if r.eng.has("sb-"+siteA+"-app") || r.eng.has("sb-"+siteA+"-db") || !r.eng.hasNet(networkName(siteA)) {
		t.Errorf("A's objects = %v", r.eng.siteObjects(siteA))
	}
}

// Suspend stops nothing when it cannot tell what to stop.
func TestSuspendStopsNothingWhenItCannotList(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(r *rig, err error)
	}{
		{"sites", func(r *rig, err error) { r.sites.mu.Lock(); r.sites.listErr = err; r.sites.mu.Unlock() }},
		{"engine", func(r *rig, err error) { r.eng.mu.Lock(); r.eng.listErr = err; r.eng.mu.Unlock() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newClusterRig(t, "node-a", nil)
			r.sites.add(siteA, "acct", example)
			r.reconcile(t, siteA, true)
			tc.fail(r, errors.New("cannot read"))
			err := r.m.Suspend(context.Background())
			if err == nil || !strings.Contains(err.Error(), "no running project was stopped") || !strings.Contains(err.Error(), "cannot read") {
				t.Fatalf("Suspend = %v", err)
			}
			if !r.eng.has("sb-"+siteA+"-app") || r.sites.get(siteA).Observed.Status != store.ContainerRunning {
				t.Errorf("a Suspend that could not list changed something: %v %+v", r.eng.siteObjects(siteA), r.sites.get(siteA).Observed)
			}
		})
	}
}

// Suspend keeps what was applied, so Unsuspend alone starts nothing: a
// project comes back when its restart sequence moves, which an aborted
// switchover does for every enabled one.
func TestUnsuspendAppliesAfterARestartSeqBump(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if err := r.m.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	r.reconcile(t, siteA, true)
	if r.eng.has("sb-" + siteA + "-app") {
		t.Fatal("a suspended manager started the project")
	}
	r.m.Unsuspend()
	r.reconcile(t, siteA, true)
	if r.eng.has("sb-" + siteA + "-app") {
		t.Fatal("Unsuspend started a project whose restart sequence did not move")
	}
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, false)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || st.Message != "" || !r.eng.has("sb-"+siteA+"-app") {
		t.Errorf("after the bump: %+v", st)
	}
}

// A planned change of the writer starts every project again on the new one.
// None is refused there for a service's name it already ran with; the
// operator is told once. The new writer knows of it from the site's record,
// the one thing it shares with the old one.
func TestAChangeOfTheWriterKeepsARunningName(t *testing.T) {
	var on atomic.Bool
	rigFor := func(node string) *rig {
		r := newRigCfg(t, func(c *Config) { c.Node, c.Hosts = node, reservedMailer(&on) })
		r.m.dataDir = t.TempDir()
		return r
	}
	a := rigFor("node-a")
	a.sites.add(siteA, "acct", mailerFile)
	a.reconcile(t, siteA, true)
	a.wantRunning(t, "on the first writer")
	on.Store(true)
	if err := a.m.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a.eng.has("sb-" + siteA + "-mailer") {
		t.Fatal("the first writer still runs it")
	}
	// What the new writer's start does in the core (RestartContainers).
	a.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.RestartSeq++
		cs.Observed.Status, cs.Observed.Message = store.ContainerStarting, ""
	})
	a.sites.add(siteB, "acct", mailerFile) // never ran anywhere

	b := rigFor("node-b")
	b.sites, b.m.sites = a.sites, a.sites
	log := logged(func() {
		b.runUntil(t, func() bool {
			return b.sites.get(siteA).Observed.Status != store.ContainerStarting && b.sites.get(siteB).Observed.Status != ""
		})
	})
	b.wantRunning(t, "on the new writer")
	if w := warnings(log, siteA); len(w) != 1 || !strings.Contains(w[0], "services.mailer") {
		t.Errorf("the operator is told: %q", w)
	}
	if obs := b.sites.get(siteB).Observed; obs.Status != store.ContainerError || !strings.Contains(obs.Message, "services.mailer: ") {
		t.Errorf("a new project with the name: %+v", obs)
	}
	if w := warnings(log, siteB); len(w) != 0 {
		t.Errorf("a refused project is said to keep its name: %q", w)
	}
}

// The apply itself refuses while suspended, whoever calls it: a refresh or a
// limits update re-applies without passing the loop's checks.
func TestApplyRefusesWhileSuspended(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	if err := r.m.Suspend(context.Background()); err != nil {
		t.Fatal(err)
	}
	cs := r.sites.get(siteA)
	r.m.apply(context.Background(), cs, composeHash(cs))
	if n := r.eng.createdCount(); n != 0 {
		t.Errorf("a suspended manager's apply created %d containers", n)
	}
	if st := r.sites.get(siteA).Observed; !reflect.DeepEqual(st, ext.ContainerState{}) {
		t.Errorf("a suspended manager's apply recorded %+v", st)
	}
	r.m.mu.Lock()
	defer r.m.mu.Unlock()
	if len(r.m.cancels) != 0 || !r.m.retryAt[siteA].IsZero() {
		t.Error("a refused apply left something behind")
	}
}

// halt stops the manager the way it can happen between a site's entry check
// and its work: Suspend's flag, or the writer moving away.
var halts = []struct {
	name string
	halt func(r *rig, w *atomic.Bool)
}{
	{"suspended", func(r *rig, _ *atomic.Bool) { r.m.mu.Lock(); r.m.suspended = true; r.m.mu.Unlock() }},
	{"no longer the writer", func(_ *rig, w *atomic.Bool) { w.Store(false) }},
}

// A reconcile that passed its entry check before the manager halted changes
// nothing: here a stopped site's teardown, which no apply guards.
func TestReconcileLeavesASiteAloneOnceHalted(t *testing.T) {
	for _, tc := range halts {
		t.Run(tc.name, func(t *testing.T) {
			var w atomic.Bool
			w.Store(true)
			r := newClusterRig(t, "node-a", &w)
			r.sites.add(siteA, "acct", example)
			r.reconcile(t, siteA, true)
			before := r.sites.get(siteA).Observed
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
			r.sites.mu.Lock()
			r.sites.onGet = func(string) { tc.halt(r, &w) } // after reconcileID's check
			r.sites.mu.Unlock()
			r.reconcile(t, siteA, true)
			if st := r.sites.get(siteA).Observed; !reflect.DeepEqual(st, before) {
				t.Errorf("a halted reconcile recorded %+v", st)
			}
			if !r.eng.has("sb-"+siteA+"-app") || !r.eng.hasNet(networkName(siteA)) {
				t.Errorf("a halted reconcile tore the site down: %v", r.eng.siteObjects(siteA))
			}
		})
	}
}

// A hold for storage or a plan decided before the manager halted stops
// nothing once it has.
func TestHoldOffLeavesAProjectAloneOnceHalted(t *testing.T) {
	for _, tc := range halts {
		t.Run(tc.name, func(t *testing.T) {
			var w atomic.Bool
			w.Store(true)
			r := newClusterRig(t, "node-a", &w)
			r.sites.add(siteA, "acct", example)
			r.reconcile(t, siteA, true)
			before := r.sites.get(siteA).Observed
			r.sites.mu.Lock()
			r.sites.bytes[siteA] = 2 << 30
			r.sites.onInfo = func(string) { tc.halt(r, &w) } // the measure, then the hold
			r.sites.mu.Unlock()
			r.m.enforceStorage(context.Background())
			if st := r.sites.get(siteA).Observed; !reflect.DeepEqual(st, before) {
				t.Errorf("a halted hold recorded %+v", st)
			}
			if !r.eng.has("sb-" + siteA + "-app") {
				t.Errorf("a halted hold stopped the project: %v", r.eng.siteObjects(siteA))
			}
		})
	}
}

// ---- networks on a shared Docker Engine ----

// A cluster node never takes over a network another node holds under the
// site's name: it creates its own, under a name of its own, and runs,
// attaches and tears down only that one.
func TestClusterNodeNeverAdoptsAnotherNodesNetwork(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.eng.putNet(networkName(siteA), objLabels(siteA, "", "node-b"), "node-b-sitebin")
	r.eng.putNet(egressName(siteA), objLabels(siteA, "", "node-b"))
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Fatalf("not running: %+v", st)
	}
	net, egress := networkName(siteA)+".node-a", egressName(siteA)+".node-a"
	for _, n := range []string{net, egress} {
		if l, ok := r.eng.networks[n]; !ok || !sameLabels(l, objLabels(siteA, "", "node-a")) {
			t.Errorf("network %s = %v, %v", n, l, ok)
		}
	}
	if b := r.eng.netOpts[egress]["com.docker.network.bridge.name"]; !strings.HasPrefix(b, "sbe") || len(b) > 15 || b == egressBridge(siteA) {
		t.Errorf("the own egress network's bridge is %q", b)
	}
	app, db := r.eng.containers["sb-"+siteA+"-app"], r.eng.containers["sb-"+siteA+"-db"]
	for _, c := range []*fakeContainer{app, db} {
		if c.body.HostConfig.NetworkMode != net || len(c.body.NetworkingConfig.EndpointsConfig) != 1 {
			t.Errorf("%s runs on %s, %v", c.name, c.body.HostConfig.NetworkMode, c.body.NetworkingConfig.EndpointsConfig)
		}
		if _, ok := c.body.NetworkingConfig.EndpointsConfig[net]; !ok {
			t.Errorf("%s has no alias on %s", c.name, net)
		}
	}
	if !slices.Contains(r.eng.attached[egress], app.id) || slices.Contains(r.eng.attached[egressName(siteA)], app.id) {
		t.Errorf("app's egress: own %v, node-b's %v", r.eng.attached[egress], r.eng.attached[egressName(siteA)])
	}
	if !slices.Contains(r.eng.attached[net], "self-sitebin") {
		t.Errorf("Sitebin is not on its own project network: %v", r.eng.attached[net])
	}
	if got := r.eng.attached[networkName(siteA)]; !slices.Equal(got, []string{"node-b-sitebin"}) {
		t.Errorf("node-b's network was joined: %v", got)
	}
	// Requests go to the service on the node's own network, not on the one
	// of the site's name.
	if h := r.sites.get(siteA).Observed.Services[0].Host; h != "sb-"+siteA+"-app."+net {
		t.Errorf("the app is reached at %s", h)
	}
	if !sameLabels(r.eng.networks[networkName(siteA)], objLabels(siteA, "", "node-b")) {
		t.Errorf("node-b's network changed: %v", r.eng.networks[networkName(siteA)])
	}

	// The scan re-attaches Sitebin to the network the project runs on.
	r.eng.mu.Lock()
	r.eng.attached[net] = slices.DeleteFunc(r.eng.attached[net], func(c string) bool { return c == "self-sitebin" })
	r.eng.mu.Unlock()
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.Services[0].Host = "sb-" + siteA + "-app" })
	r.m.fullScan(context.Background())
	if h := r.sites.get(siteA).Observed.Services[0].Host; h != "sb-"+siteA+"-app."+net {
		t.Errorf("after the scan the app is reached at %s", h)
	}
	if !slices.Contains(r.eng.attached[net], "self-sitebin") || slices.Contains(r.eng.attached[networkName(siteA)], "self-sitebin") {
		t.Errorf("after the scan: own %v, node-b's %v", r.eng.attached[net], r.eng.attached[networkName(siteA)])
	}

	if err := r.m.Stop(siteA); err != nil {
		t.Fatal(err)
	}
	if r.eng.hasNet(net) || r.eng.hasNet(egress) || !r.eng.hasNet(networkName(siteA)) || !r.eng.hasNet(egressName(siteA)) {
		t.Errorf("after Stop: %v", r.eng.siteObjects(siteA))
	}

	// The check is the network's own, too: a network of the site's name that
	// another node created in between is refused, never joined.
	if err := r.m.ensureNetwork(context.Background(), siteA, networkName(siteA), true, objLabels(siteA, "", "node-a"), nil); err == nil {
		t.Error("ensureNetwork took over another node's network")
	}
}

// A cluster node keeps the site's own name when it is free or its own,
// also a network from before the cluster (no node label): a running
// project's network keeps its name.
func TestClusterNodeKeepsTheNameItHolds(t *testing.T) {
	for _, tc := range []struct {
		name string
		node string // the label of a network already there; "-" for none
	}{
		{"free", "-"},
		{"this node's", "node-a"},
		{"from before the cluster", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newClusterRig(t, "node-a", nil)
			if tc.node != "-" {
				r.eng.putNet(networkName(siteA), objLabels(siteA, "", tc.node))
			}
			r.sites.add(siteA, "acct", example)
			r.reconcile(t, siteA, true)
			if mode := r.eng.containers["sb-"+siteA+"-app"].body.HostConfig.NetworkMode; mode != networkName(siteA) {
				t.Errorf("the project runs on %s", mode)
			}
			want := []string{networkName(siteA), egressName(siteA), "sb-" + siteA + "-app", "sb-" + siteA + "-db"}
			sort.Strings(want)
			if got := r.eng.siteObjects(siteA); !slices.Equal(got, want) {
				t.Errorf("objects = %v", got)
			}
			if !slices.Contains(r.eng.attached[networkName(siteA)], "self-sitebin") {
				t.Error("Sitebin is not on the project network")
			}
		})
	}
}

// A single instance takes a network of the site's name, whoever labelled
// it, as before cluster mode.
func TestSingleInstanceAdoptsTheSitesNetwork(t *testing.T) {
	r := newRig(t)
	r.eng.putNet(networkName(siteA), objLabels(siteA, "", "node-b"))
	if err := r.m.ensureNetwork(context.Background(), siteA, networkName(siteA), true, objLabels(siteA, "", ""), nil); err != nil {
		t.Fatal(err)
	}
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if mode := r.eng.containers["sb-"+siteA+"-app"].body.HostConfig.NetworkMode; mode != networkName(siteA) {
		t.Errorf("the project runs on %s", mode)
	}
}

// Sitebin's web traffic to a project counts on its own network's name too.
func TestWebTrafficOnANodesOwnNetwork(t *testing.T) {
	r := newClusterRig(t, "node-a", nil)
	r.m.ifaces = &fakeIfaces{m: map[string]IfCounters{sitebinMAC: {Rx: 7, Tx: 3}}}
	r.eng.selfNets = map[string]Endpoint{
		networkName(siteA) + ".node-a": {MacAddress: sitebinMAC},
		egressName(siteA) + ".node-a":  {MacAddress: sitebinMAC},
	}
	got := r.m.webCounters(context.Background())
	if len(got) != 1 || got[siteA] != (IfCounters{Rx: 7, Tx: 3}) {
		t.Errorf("web counters = %v", got)
	}
}

// ---- removal by node ----

func TestRemoveNodeContainers(t *testing.T) {
	setup := func() *fakeEngine {
		f := newFakeEngine()
		f.put("sb-"+siteA+"-app", objLabels(siteA, "app", "node-a"), "running")
		f.put("sb-"+siteA+"-db", objLabels(siteA, "db", "node-a"), "running")
		f.putNet("sb-"+siteA, objLabels(siteA, "", "node-a"), "self")
		f.put("sb-"+siteY+"-app", objLabels(siteY, "app", ""), "running")
		f.putNet("sb-"+siteY, objLabels(siteY, "", ""), "self")
		f.put("sb-"+siteZ+"-app", objLabels(siteZ, "app", "node-b"), "running")
		f.putNet("sb-"+siteZ, objLabels(siteZ, "", "node-b"), "self")
		// Not Sitebin's, though one carries the node label: the fake lists
		// them whatever the filter, so removeLabelled is what leaves them.
		f.put("postgres", map[string]string{labelNode: "node-a"}, "running")
		f.put("redis", nil, "running")
		f.putNet("backend", map[string]string{labelNode: "node-a"})
		f.putNet("bridge", nil)
		return f
	}
	foreignLeft := func(f *fakeEngine) bool {
		return f.has("postgres") && f.has("redis") && f.hasNet("backend") && f.hasNet("bridge")
	}

	f := setup()
	n, err := removeLabelled(context.Background(), f, labelManaged, "node-a", false, "self")
	if err != nil || n != 2 {
		t.Fatalf("own only: %d, %v", n, err)
	}
	if got := f.siteObjects(siteA); len(got) != 0 {
		t.Errorf("own objects left: %v", got)
	}
	if len(f.siteObjects(siteY)) != 2 || len(f.siteObjects(siteZ)) != 2 || !foreignLeft(f) {
		t.Errorf("own only removed more: Y %v Z %v", f.siteObjects(siteY), f.siteObjects(siteZ))
	}

	f = setup()
	n, err = removeLabelled(context.Background(), f, labelManaged, "node-a", true, "self")
	if err != nil || n != 3 {
		t.Fatalf("own and unlabelled: %d, %v", n, err)
	}
	if len(f.siteObjects(siteA)) != 0 || len(f.siteObjects(siteY)) != 0 {
		t.Errorf("left: A %v Y %v", f.siteObjects(siteA), f.siteObjects(siteY))
	}
	if len(f.siteObjects(siteZ)) != 2 || !foreignLeft(f) {
		t.Errorf("another node's or a foreign object went: Z %v", f.siteObjects(siteZ))
	}

	// A listing that fails removes nothing.
	f = setup()
	f.listErr = errors.New("engine down")
	if n, err := removeLabelled(context.Background(), f, labelManaged, "node-a", true, "self"); err == nil || n != 0 || len(f.siteObjects(siteA)) != 3 {
		t.Errorf("a failed listing: %d, %v, A %v", n, err, f.siteObjects(siteA))
	}

	// A container that cannot be removed is reported, and the rest go.
	f = setup()
	f.removeErr["sb-"+siteA+"-db"] = errors.New("device or resource busy")
	n, err = removeLabelled(context.Background(), f, labelManaged, "node-a", false, "self")
	if err == nil || !strings.Contains(err.Error(), "device or resource busy") || n != 1 || f.has("sb-"+siteA+"-app") || !f.has("sb-"+siteA+"-db") {
		t.Errorf("a removal that fails: %d, %v, A %v", n, err, f.siteObjects(siteA))
	}

	if _, err := RemoveNodeContainers(context.Background(), "unix:///x", "", true, "self"); err == nil {
		t.Error("no node id removed something")
	}
	if _, err := RemoveNodeContainers(context.Background(), "ftp://x", "node-a", true, ""); err == nil {
		t.Error("a docker host that cannot be used is no error")
	}
}

// Sitebin's own container is the one configured (SITEBIN_CONTAINERS_SELF),
// else the one detected: for the manager and for RemoveNodeContainers alike.
func TestSelfIsTheConfiguredOneElseDetected(t *testing.T) {
	if got := selfOrDetect("configured-id"); got != "configured-id" {
		t.Errorf("selfOrDetect(configured) = %q", got)
	}
	if got, want := selfOrDetect(""), detectSelf(); got != want {
		t.Errorf("selfOrDetect(\"\") = %q, detectSelf = %q", got, want)
	}
}

// ---- the puller ----

type pullerRig struct {
	p       *Puller
	eng     *fakeEngine
	sites   *fakeSites
	mu      sync.Mutex
	reports [][]string
}

func newPullerRig(t *testing.T) *pullerRig {
	t.Helper()
	dir := t.TempDir()
	pr := &pullerRig{eng: newFakeEngine(), sites: newFakeSites()}
	p, err := NewPuller(Config{DockerHost: "unix:///x", DataDir: dir}, pr.sites, func(missing []string) {
		pr.mu.Lock()
		pr.reports = append(pr.reports, missing)
		pr.mu.Unlock()
	})
	if err != nil {
		t.Fatal(err)
	}
	p.eng = pr.eng // never the host's Engine
	pr.p = p
	t.Cleanup(func() {
		if left, _ := os.ReadDir(dir); len(left) != 0 {
			t.Errorf("the puller wrote to the data root: %v", left)
		}
	})
	return pr
}

func (pr *pullerRig) last(t *testing.T) []string {
	t.Helper()
	pr.mu.Lock()
	defer pr.mu.Unlock()
	if len(pr.reports) == 0 {
		t.Fatal("no report")
	}
	return pr.reports[len(pr.reports)-1]
}

func TestPullerPullsMissingImagesOfEnabledProjects(t *testing.T) {
	pr := newPullerRig(t)
	pr.sites.add(siteA, "acct", example)                                          // node + mysql
	pr.sites.add(siteB, "acct", "services:\n  web:\n    image: alpine-node-22\n") // node again
	mysql := catalog["mysql-8.4"]
	pr.eng.images[mysql.Ref()] = true // already here

	pr.p.round(context.Background())
	if !slices.Equal(pr.eng.pulled, []string{"node"}) {
		t.Errorf("pulled = %v", pr.eng.pulled)
	}
	if got := pr.last(t); len(got) != 0 {
		t.Errorf("missing = %v", got)
	}
	pr.p.round(context.Background())
	if len(pr.eng.pulled) != 1 {
		t.Errorf("an image already here was pulled again: %v", pr.eng.pulled)
	}
	if n := pr.eng.createdCount(); n != 0 {
		t.Errorf("the puller created %d containers", n)
	}
}

func TestPullerReportsWhatItCouldNotPull(t *testing.T) {
	pr := newPullerRig(t)
	pr.sites.add(siteA, "acct", example)
	pr.sites.add(siteB, "acct", "services:\n  web:\n    image: alpine-dotnet-10\n")
	pr.eng.pullHook = func(_ context.Context, repo string) error {
		if repo == "mysql" || repo == "node" {
			return errors.New("toomanyrequests: rate limit")
		}
		return nil
	}
	pr.p.round(context.Background())
	want := []string{catalog["mysql-8.4"].Display, catalog["alpine-node-22"].Display}
	sort.Strings(want)
	if got := pr.last(t); !slices.Equal(got, want) {
		t.Errorf("missing = %v, want %v", got, want)
	}
	if !slices.Equal(pr.eng.pulled, []string{catalog["alpine-dotnet-10"].Repo}) {
		t.Errorf("pulled = %v", pr.eng.pulled)
	}

	// The next round that gets them reports nothing missing.
	pr.eng.pullHook = nil
	pr.p.round(context.Background())
	if got := pr.last(t); len(got) != 0 {
		t.Errorf("missing after a good round = %v", got)
	}

	// Sites that cannot be listed are no round: nothing is reported.
	pr.sites.listErr = errors.New("cannot read")
	n := len(pr.reports)
	pr.p.round(context.Background())
	if len(pr.reports) != n {
		t.Error("a round that could not list the sites reported")
	}
}

func TestPullerSkipsDisabledLockedExpiredAndBrokenCompose(t *testing.T) {
	pr := newPullerRig(t)
	pr.sites.add(siteA, "acct", "services:\n  db:\n    image: alpine-postgres-18\n").Enabled = false
	pr.sites.add(siteB, "acct", "services:\n  web:\n    image: alpine-dotnet-10\n").Locked = true
	pr.sites.add(siteY, "acct", "services:\n  db:\n    image: mysql-8.4\n").Expired = true
	pr.sites.add(siteZ, "acct", "services:\n  web:\n    image: nginx\n")
	broken := pr.sites.add("cccccccccccccccccccccccccc", "acct", "")
	broken.Compose, broken.ComposeErr = nil, store.ComposeFile+" is missing"
	pr.sites.add("dddddddddddddddddddddddddd", "acct", "services:\n  web:\n    image: alpine-node-22\n").Container = false

	pr.p.round(context.Background())
	if len(pr.eng.pulled) != 0 {
		t.Errorf("pulled = %v", pr.eng.pulled)
	}
	if got := pr.last(t); len(got) != 0 {
		t.Errorf("missing = %v", got)
	}
}

// A Docker Engine that does not answer whether it has an image holds a
// round up for imageCheckTimeout per image, not for ever: the round ends
// and reports those images missing, without trying to pull them.
func TestPullerBoundsTheImageCheck(t *testing.T) {
	pr := newPullerRig(t)
	pr.sites.add(siteA, "acct", example)
	old := imageCheckTimeout
	imageCheckTimeout = 50 * time.Millisecond
	release := make(chan struct{})
	t.Cleanup(func() { close(release); imageCheckTimeout = old })
	pr.eng.existsHook = func(ctx context.Context, _ string) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-release: // a check deaf to its context, were there no bound
			return errors.New("released")
		}
	}
	done := make(chan struct{})
	go func() { defer close(done); pr.p.round(context.Background()) }()
	select {
	case <-done:
	case <-time.After(waitFor):
		t.Fatal("a round with an Engine that does not answer never ended")
	}
	want := []string{catalog["mysql-8.4"].Display, catalog["alpine-node-22"].Display}
	sort.Strings(want)
	if got := pr.last(t); !slices.Equal(got, want) {
		t.Errorf("missing = %v, want %v", got, want)
	}
	if len(pr.eng.pulled) != 0 {
		t.Errorf("pulled = %v", pr.eng.pulled)
	}
}

// Run pulls at once, and ends with its context.
func TestPullerRunsAtOnceAndStops(t *testing.T) {
	pr := newPullerRig(t)
	pr.sites.add(siteA, "acct", example)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); pr.p.Run(ctx) }()
	deadline := time.Now().Add(waitFor)
	for {
		pr.mu.Lock()
		n := len(pr.reports)
		pr.mu.Unlock()
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("Run did not pull at once")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(waitFor):
		t.Fatal("Run did not end with its context")
	}
	pr.eng.mu.Lock()
	pulled := len(pr.eng.pulled)
	pr.eng.mu.Unlock()
	if pulled != 2 {
		t.Errorf("pulled %d images", pulled)
	}
}

// ---- databases ----

func TestDatabaseSites(t *testing.T) {
	const (
		siteC = "cccccccccccccccccccccccccc"
		siteD = "dddddddddddddddddddddddddd"
		siteE = "eeeeeeeeeeeeeeeeeeeeeeeeee"
		siteF = "ffffffffffffffffffffffffff"
	)
	sites := []ext.ContainerSite{
		{ViewID: siteZ, Container: true, Enabled: true, Compose: []byte("services:\n  db:\n    image: mysql-8.4\n")},
		{ViewID: siteF, Container: true, Enabled: true, Compose: []byte("services:\n  web:\n    image: alpine-node-22\n  db:\n    image: alpine-postgres-18\n")},
		{ViewID: siteA, Container: true, Enabled: true, Compose: []byte(example)},
		{ViewID: siteB, Container: true, Enabled: true, Compose: []byte("services:\n  web:\n    image: alpine-node-22\n")},
		{ViewID: siteC, Container: true, Enabled: false, Compose: []byte("services:\n  db:\n    image: mysql-8.4\n")},
		{ViewID: siteD, Container: true, Enabled: true, ComposeErr: store.ComposeFile + " is missing"},
		{ViewID: siteE, Container: true, Enabled: true, Compose: []byte("services:\n  db:\n    image: mysql-8.4\n    ports: [3306]\n")},
		{ViewID: siteY, Container: false, Enabled: true, Compose: []byte("services:\n  db:\n    image: mysql-8.4\n")},
	}
	if got := DatabaseSites(sites); !slices.Equal(got, []string{siteA, siteF, siteZ}) {
		t.Errorf("DatabaseSites = %v", got)
	}
	if DatabaseSites(nil) != nil {
		t.Error("no sites listed some")
	}
	for _, tc := range []struct {
		compose string
		want    bool
	}{
		{example, true},
		{"services:\n  db:\n    image: mysql-8.4\n", true},
		{"services:\n  web:\n    image: alpine-node-22\n", false},
		{"services:\n  db:\n    image: alpine-postgres-18\n", true},
		{"services:\n  web:\n    image: alpine-dotnet-10\n  db:\n    image: alpine-postgres-18\n", true},
		{"services:\n  db:\n    image: mysql-8.4\n    ports: [3306]\n", false},
		{"not: [yaml", false},
		{"", false},
	} {
		if got := UsesDatabase([]byte(tc.compose)); got != tc.want {
			t.Errorf("UsesDatabase(%q) = %v", tc.compose, got)
		}
	}
}

// What UsesDatabase means comes from the catalogue: a service on any image
// that keeps database files (DataPaths), and on no other. The next database
// image added to the catalogue is covered without a change here.
func TestUsesDatabaseFollowsTheCatalogue(t *testing.T) {
	databases := 0
	for name, img := range catalog {
		compose := []byte("services:\n  s:\n    image: " + name + "\n")
		if _, err := Parse(compose); err != nil {
			t.Fatalf("a service on %s alone does not parse: %v", name, err)
		}
		want := len(img.DataPaths) > 0
		if want {
			databases++
		}
		if got := UsesDatabase(compose); got != want {
			t.Errorf("UsesDatabase(%s) = %v, its DataPaths are %v", name, got, img.DataPaths)
		}
	}
	if databases < 2 {
		t.Errorf("the catalogue has %d database images; mysql-8.4 and alpine-postgres-18 keep database files", databases)
	}
}

// A node that leaves its cluster takes its replicas off the Engine, and nothing
// else: no project, no other node's replica, and none that names no node.
func TestRemoveNodeReplicas(t *testing.T) {
	replica := func(site, node string) map[string]string {
		l := map[string]string{labelReplica: "true", labelSite: site, labelService: "db", labelFolder: "db"}
		if node != "" {
			l[labelNode] = node
		}
		return l
	}
	setup := func() *fakeEngine {
		f := newFakeEngine()
		f.put("own", replica(siteA, "node-a"), "running")
		f.putNet("own", replica(siteA, "node-a"), "self")
		f.put("own-too", replica(siteY, "node-a"), "exited")
		f.putNet("own-too", replica(siteY, "node-a"))
		f.put("other", replica(siteA, "node-b"), "running")
		f.putNet("other", replica(siteA, "node-b"), "self")
		f.put("nobody", replica(siteA, ""), "running")
		f.put("project", objLabels(siteA, "app", "node-a"), "running")
		f.putNet("project", objLabels(siteA, "", "node-a"), "self")
		return f
	}
	f := setup()
	if n, err := removeLabelled(t.Context(), f, labelReplica, "node-a", false, "self"); err != nil || n != 2 {
		t.Fatalf("%d, %v", n, err)
	}
	for _, name := range []string{"own", "own-too"} {
		if f.has(name) || f.hasNet(name) {
			t.Errorf("%s is left", name)
		}
	}
	if !f.has("other") || !f.hasNet("other") || !f.has("nobody") || !f.has("project") || !f.hasNet("project") {
		t.Error("more than the node's replicas went")
	}
	f = setup()
	f.listErr = errors.New("engine down")
	if n, err := removeLabelled(t.Context(), f, labelReplica, "node-a", false, "self"); err == nil || n != 0 || !f.has("own") {
		t.Errorf("a failed listing: %d, %v", n, err)
	}
	if _, err := RemoveNodeReplicas(t.Context(), "unix:///x", "", "self"); err == nil {
		t.Error("no node id removed something")
	}
}
