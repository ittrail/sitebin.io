//go:build ee

package containers

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

const webOnly = "services:\n  web:\n    image: alpine-node-22\n    volumes: ['web:/usr/src/app']\n"

// asBefore makes the site's containers ones of an earlier version.
func (r *rig) asBefore(id string) {
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	for _, c := range r.eng.containers {
		if c.body.Labels[labelSite] == id {
			delete(c.body.Labels, labelVolumes)
		}
	}
}

// ids are the ids of the site's containers, by service: a container made again
// has another one.
func (r *rig) ids(id string) map[string]string {
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	out := map[string]string{}
	for _, c := range r.eng.containers {
		if c.body.Labels[labelSite] == id {
			out[c.body.Labels[labelService]] = c.id
		}
	}
	return out
}

// running starts the projects and makes them ones of an earlier version.
func (r *rig) running(t *testing.T, sites map[string]string) {
	t.Helper()
	for id, compose := range sites {
		r.sites.add(id, "acct", compose)
		r.reconcile(t, id, true)
		if st := r.sites.get(id).Observed; st.Status != store.ContainerRunning {
			t.Fatalf("%s: %+v", id, st)
		}
		r.asBefore(id)
	}
	r.eng.mu.Lock()
	r.eng.stops = nil
	r.eng.mu.Unlock()
}

// The one recreation after an update goes by the storage an ended plan keeps
// while its grace runs, not by the smaller caps the site already carries.
func TestAnEndedPlansProjectIsCreatedAgainInItsGrace(t *testing.T) {
	for name, c := range map[string]struct {
		site, account int64
		unmeasured    bool
	}{
		"within the caps it keeps":                  {site: 1000, account: 1000},
		"without a cap there is nothing to measure": {unmeasured: true},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.running(t, map[string]string{siteA: webOnly})
			before := r.ids(siteA)
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.MaxBytes, cs.AccountCap, cs.AccountOthers = 100, 100, 50 })
			r.sites.bytes[siteA], r.sites.infoGone = 900, c.unmeasured
			r.m.KeepStorage(func(string) (int64, int64, bool) { return c.site, c.account, true })
			r.m.fullScan(context.Background())
			r.reconcile(t, siteA, false)
			if st, after := r.sites.get(siteA).Observed, r.ids(siteA); st.Status != store.ContainerRunning || len(after) != 1 || same(before, after) {
				t.Errorf("%+v, containers before %v, after %v", st, before, after)
			}
		})
	}
}

// setUnknown makes the saved defaults unreadable, or known again with nil.
func setUnknown(b *LimitBook, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.err = err
}

func same(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

// A running project with containers of an earlier version, which mounted its
// folders without a look at them, is created again, once: the app first, then
// the database with time to write out what it holds, never two at once.
func TestAProjectOfAnEarlierVersionIsCreatedAgainOnce(t *testing.T) {
	r := newRig(t)
	r.running(t, map[string]string{siteA: example})
	before := r.ids(siteA)

	r.m.fullScan(context.Background())
	if !same(before, r.ids(siteA)) {
		t.Fatal("the full scan itself created it again")
	}
	r.reconcile(t, siteA, false)

	after := r.ids(siteA)
	if len(after) != 2 || after["app"] == before["app"] || after["db"] == before["db"] {
		t.Fatalf("containers before %v, after %v", before, after)
	}
	for _, c := range r.eng.containers {
		if c.body.Labels[labelVolumes] == "" || c.state != "running" {
			t.Errorf("%s: labels %v, %s", c.name, c.body.Labels, c.state)
		}
	}
	app, db := "sb-"+siteA+"-app", "sb-"+siteA+"-db"
	want := []stopped{{app, appGrace}, {db, dbGrace}}
	if !slices.Equal(r.eng.stops, want) {
		t.Errorf("stops = %v, want %v", r.eng.stops, want)
	}
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || st.Message != "" {
		t.Errorf("state = %+v", st)
	}

	r.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	r.m.fullScan(context.Background())
	r.reconcile(t, siteA, false)
	if !same(after, r.ids(siteA)) {
		t.Error("it was created again a second time")
	}
}

// One project at a time, with a pause in between.
func TestProjectsAreCreatedAgainOneByOne(t *testing.T) {
	r := newRig(t)
	now := time.Now()
	r.m.now = func() time.Time { return now }
	r.running(t, map[string]string{siteA: webOnly, siteB: webOnly})
	a, b := r.ids(siteA), r.ids(siteB)
	r.m.fullScan(context.Background())

	// While A's app is stopping, B's turn does nothing.
	r.eng.stopHook = func(context.Context, string) {
		r.eng.mu.Lock()
		r.eng.stopHook = nil
		r.eng.mu.Unlock()
		now = now.Add(time.Hour)
		r.reconcile(t, siteB, false)
		if !same(b, r.ids(siteB)) {
			t.Error("two projects were away at once")
		}
	}
	r.reconcile(t, siteA, false)
	if same(a, r.ids(siteA)) {
		t.Fatal("A was not created again")
	}
	r.reconcile(t, siteB, false)
	if !same(b, r.ids(siteB)) {
		t.Error("no pause between two projects")
	}
	now = now.Add(renewEvery)
	r.reconcile(t, siteB, false)
	if same(b, r.ids(siteB)) {
		t.Error("B was not created again after the pause")
	}
}

// What is stopped stays stopped, whoever stopped it, and nothing without a
// folder is touched.
func TestOnlyWhatRunsIsCreatedAgain(t *testing.T) {
	for name, stop := range map[string]func(r *rig){
		"by its owner": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
		},
		"by its storage": func(r *rig) {
			r.sites.bytes[siteA] = 2 << 30
			r.m.enforceStorage(context.Background())
		},
		"by the plan": func(r *rig) {
			r.caps["acct"] = 0
			r.m.enforcePlans(context.Background())
		},
		"by the operator": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Locked = true })
		},
		"by its expiry": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Expired = true })
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.running(t, map[string]string{siteA: webOnly})
			r.m.fullScan(context.Background()) // it is due now
			stop(r)
			created := r.eng.created
			for range 3 {
				r.reconcile(t, siteA, false)
				r.m.fullScan(context.Background())
			}
			if len(r.eng.containers) != 0 || r.eng.created != created {
				t.Errorf("%d containers, %d created", len(r.eng.containers), r.eng.created-created)
			}
			if st := r.sites.get(siteA).Observed.Status; st != store.ContainerStopped {
				t.Errorf("status = %s", st)
			}
		})
	}
	t.Run("no folder", func(t *testing.T) {
		r := newRig(t)
		r.running(t, map[string]string{siteA: "services:\n  web:\n    image: alpine-node-22\n"})
		before := r.ids(siteA)
		r.m.fullScan(context.Background())
		r.reconcile(t, siteA, false)
		if !same(before, r.ids(siteA)) {
			t.Error("a project without a folder was created again")
		}
	})
}

// In a cluster only the writer looks and creates again.
func TestOnlyTheWriterCreatesProjectsAgain(t *testing.T) {
	writer := true
	r := newRigCfg(t, func(c *Config) { c.Node, c.Writer = "n1", func() bool { return writer } })
	r.running(t, map[string]string{siteA: webOnly})
	r.m.fullScan(context.Background())
	before, asked := r.ids(siteA), len(r.sites.asked)
	writer = false
	r.m.fullScan(context.Background())
	r.reconcile(t, siteA, false)
	if !same(before, r.ids(siteA)) || len(r.sites.asked) != asked {
		t.Error("a node that is not the writer acted on a project")
	}
}

// A link that was at the top of a site's files is taken away before any
// container starts, and the project that had it is created again without its
// turn: Docker may have restarted a container into where the link led.
func TestALinkAtTheTopIsTakenAwayFirst(t *testing.T) {
	r := newRig(t)
	now := time.Now()
	r.m.now = func() time.Time { return now }
	r.running(t, map[string]string{siteA: webOnly, siteB: webOnly})
	r.m.fullScan(context.Background())
	r.reconcile(t, siteA, false) // A is new, and the pause has begun
	a, b := r.ids(siteA), r.ids(siteB)

	const siteC = "cccccccccccccccccccccccccc"
	r.sites.add(siteC, "acct", webOnly)
	r.sites.links = map[string]int{siteA: 1}
	r.sites.asked = nil
	created := r.eng.created
	r.eng.existsHook = func(context.Context, string) error {
		if !slices.Contains(r.sites.asked, siteA) || !slices.Contains(r.sites.asked, siteB) || !slices.Contains(r.sites.asked, siteC) {
			t.Errorf("a project was started when only %v had been looked at", r.sites.asked)
		}
		return nil
	}
	r.m.fullScan(context.Background())
	if r.eng.created == created {
		t.Fatal("the scan started nothing")
	}
	r.reconcile(t, siteB, false)
	if !same(b, r.ids(siteB)) {
		t.Error("B did not wait for its turn")
	}
	r.reconcile(t, siteA, false)
	if same(a, r.ids(siteA)) {
		t.Error("the project with the link waited for its turn")
	}
	a = r.ids(siteA)
	r.m.fullScan(context.Background())
	r.reconcile(t, siteA, false)
	if !same(a, r.ids(siteA)) {
		t.Error("it was created again twice for one link")
	}
}

// An app that runs is not taken down for a plan or a registry that does not
// answer now, nor for a file this version would refuse.
func TestAProjectRunsOnWhenItCannotBeCreatedAgain(t *testing.T) {
	down := errors.New("down")
	for name, c := range map[string]struct {
		broken func(r *rig)
		mended func(r *rig)
	}{
		"plan": {
			func(r *rig) { r.capErr = down },
			func(r *rig) { r.capErr = nil },
		},
		"registry": {
			func(r *rig) {
				clear(r.eng.images)
				r.eng.pullHook = func(context.Context, string) error { return down }
			},
			func(r *rig) { r.eng.pullHook = nil },
		},
		"defaults": {
			func(r *rig) { setUnknown(r.m.limits, down) },
			func(r *rig) { setUnknown(r.m.limits, nil) },
		},
		"storage": {
			func(r *rig) { r.sites.infoGone = true },
			func(r *rig) { r.sites.infoGone = false },
		},
		"runtime": {
			func(r *rig) { r.m.setupErr = down },
			func(r *rig) { r.m.setupErr = nil },
		},
		"file": {
			func(r *rig) {
				r.sites.update(siteA, func(cs *ext.ContainerSite) {
					cs.Compose = []byte(strings.ReplaceAll(webOnly, "alpine-node-22", "no-longer"))
					cs.Observed.AppliedHash, cs.Observed.RanHash = composeHash(*cs), fileHash(*cs)
				})
			},
			nil,
		},
		"folder above the data": {
			func(r *rig) {
				r.sites.update(siteA, func(cs *ext.ContainerSite) {
					cs.Compose = []byte("services:\n  web:\n    image: mysql-8.4\n    volumes: ['web:/var/lib']\n")
					cs.Observed.AppliedHash, cs.Observed.RanHash = composeHash(*cs), fileHash(*cs)
				})
			},
			nil,
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			now := time.Now()
			r.m.now = func() time.Time { return now }
			r.running(t, map[string]string{siteA: webOnly})
			before := r.ids(siteA)
			c.broken(r)
			for range 3 {
				r.m.fullScan(context.Background())
				r.reconcile(t, siteA, false)
				now = now.Add(retryAfter)
			}
			if st := r.sites.get(siteA).Observed; !same(before, r.ids(siteA)) || st.Status != store.ContainerRunning || len(r.eng.stops) != 0 {
				t.Fatalf("it does not run on: %+v, stops %v", st, r.eng.stops)
			}
			if c.mended == nil {
				return
			}
			c.mended(r)
			r.reconcile(t, siteA, false)
			if same(before, r.ids(siteA)) {
				t.Error("it was not created again later")
			}
		})
	}
}

// Sitebin ending in the middle leaves a project that the next start brings
// back, and an owner's Stop ends the wait for a database.
func TestCreatingAgainCanEndInTheMiddle(t *testing.T) {
	r := newRig(t)
	r.running(t, map[string]string{siteA: example})
	r.m.fullScan(context.Background())
	ctx, cancel := context.WithCancel(context.Background())
	r.eng.stopHook = func(_ context.Context, name string) {
		if strings.HasSuffix(name, "-db") {
			cancel()
		}
	}
	r.m.reconcileID(ctx, siteA, false)
	cs := r.sites.get(siteA)
	if cs.Observed.Status == store.ContainerRunning || cs.Observed.AppliedHash != "" {
		t.Fatalf("state = %+v: nothing would start it again", cs.Observed)
	}
	r.eng.stopHook = nil
	r.reconcile(t, siteA, false)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || len(r.ids(siteA)) != 2 {
		t.Errorf("after the next start: %+v", st)
	}
	if want := (stopped{containerName(siteA, "db"), dbGrace}); r.eng.stops[len(r.eng.stops)-1] != want {
		t.Errorf("stops = %v, want the database's last, with its minute", r.eng.stops)
	}

	r = newRig(t)
	r.running(t, map[string]string{siteA: example})
	r.m.fullScan(context.Background())
	stopped := make(chan error, 1)
	r.eng.stopHook = func(ctx context.Context, name string) {
		if strings.HasSuffix(name, "-db") {
			r.eng.mu.Lock()
			r.eng.stopHook = nil
			r.eng.mu.Unlock()
			go func() { stopped <- r.m.Stop(siteA) }()
			<-ctx.Done()
		}
	}
	r.reconcile(t, siteA, false)
	if err := <-stopped; err != nil {
		t.Fatal(err)
	}
	if st := r.sites.get(siteA).Observed.Status; st != store.ContainerStopped || len(r.eng.containers) != 0 {
		t.Errorf("after Stop: %s, %d containers", st, len(r.eng.containers))
	}
}

// While a project that is created again waits for an image, its owner's Stop and
// a change of the site's mode do not wait with it, and leave nothing running.
func TestNobodyWaitsForTheImageOfAProjectCreatedAgain(t *testing.T) {
	for name, end := range map[string]func(r *rig) error{
		"a Stop": func(r *rig) error {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
			return r.m.Stop(siteA)
		},
		"another mode": func(r *rig) error {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
			if err := r.m.Stop(siteA); err != nil {
				return err
			}
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Container = false })
			return nil
		},
		"another writer": func(r *rig) error { return r.m.Suspend(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.running(t, map[string]string{siteA: example})
			r.m.fullScan(context.Background())
			clear(r.eng.images)
			ended := make(chan error, 1)
			r.eng.pullHook = func(ctx context.Context, _ string) error {
				go func() { ended <- end(r) }()
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(5 * time.Second):
					t.Error("the pull went on")
					return errors.New("registry down")
				}
			}
			created := r.eng.created
			r.reconcile(t, siteA, false)
			if err := <-ended; err != nil {
				t.Fatal(err)
			}
			r.eng.pullHook = nil
			r.reconcile(t, siteA, false)
			if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || len(r.ids(siteA)) != 0 || r.eng.created != created {
				t.Errorf("%+v, containers %v, %d created", st, r.ids(siteA), r.eng.created-created)
			}
		})
	}
}

// An image that does not arrive in time changes nothing: the project runs on,
// and other projects have their turn.
func TestAnImageThatDoesNotArriveLeavesTheProjectRunning(t *testing.T) {
	old := renewPull
	renewPull = 10 * time.Millisecond
	defer func() { renewPull = old }()
	r := newRig(t)
	now := time.Now()
	r.m.now = func() time.Time { return now }
	r.running(t, map[string]string{siteA: example, siteB: webOnly})
	a, b := r.ids(siteA), r.ids(siteB)
	r.m.fullScan(context.Background())
	clear(r.eng.images)
	r.eng.pullHook = func(ctx context.Context, repo string) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Second):
			t.Error("the pull has no end")
			return errors.New("registry down")
		}
	}
	r.reconcile(t, siteA, false)
	if st := r.sites.get(siteA).Observed; !same(a, r.ids(siteA)) || st.Status != store.ContainerRunning || st.AppliedHash == "" || len(r.eng.stops) != 0 {
		t.Fatalf("it does not run on: %+v, stops %v", st, r.eng.stops)
	}
	r.eng.pullHook = nil
	now = now.Add(renewEvery)
	r.reconcile(t, siteB, false)
	if same(b, r.ids(siteB)) {
		t.Error("the other project did not get its turn")
	}
	now = now.Add(retryAfter)
	r.reconcile(t, siteA, false)
	if same(a, r.ids(siteA)) {
		t.Error("it was not created again later")
	}
}

// Whatever ends a project gives its database the time to write out what it
// holds, after the app: also of a file that can no longer be read.
func TestADatabaseHasItsTimeHoweverItEnds(t *testing.T) {
	ctx := context.Background()
	const dbFirst = "services:\n  a-db:\n    image: alpine-postgres-18\n    volumes: ['db:/var/lib/postgresql']\n" +
		"  web:\n    image: alpine-node-22\n    volumes: ['web:/usr/src/app']\n"
	for name, end := range map[string]func(r *rig){
		"a Stop": func(r *rig) {
			if err := r.m.Stop(siteA); err != nil {
				t.Error(err)
			}
		},
		"a new file": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = append(cs.Compose, '\n') })
			r.reconcile(t, siteA, false)
		},
		"a file nobody can read": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte("services: [") })
			r.reconcile(t, siteA, false)
		},
		"that, and a link among its folders": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) {
				cs.Compose = []byte("services: [")
				cs.Observed.AppliedHash, cs.Observed.RanHash = composeHash(*cs), fileHash(*cs)
			})
			r.sites.links = map[string]int{siteA: 1}
			r.m.fullScan(ctx)
			r.reconcile(t, siteA, false)
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.running(t, map[string]string{siteA: dbFirst})
			end(r)
			want := []stopped{{containerName(siteA, "web"), appGrace}, {containerName(siteA, "a-db"), dbGrace}}
			if !slices.Equal(r.eng.stops, want) {
				t.Errorf("stops = %v, want %v", r.eng.stops, want)
			}
		})
	}
}

// The operator reads of a database that was killed because its time was over.
func TestAKilledDatabaseIsLogged(t *testing.T) {
	for name, c := range map[string]struct {
		code int
		want bool
	}{"killed": {137, true}, "ended by itself": {0, false}, "ended with an error": {1, false}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.running(t, map[string]string{siteA: example})
			r.eng.stopHook = func(_ context.Context, name string) {
				r.eng.mu.Lock()
				defer r.eng.mu.Unlock()
				r.eng.containers[name].exit = c.code
			}
			out := logged(func() {
				if err := r.m.Stop(siteA); err != nil {
					t.Error(err)
				}
			})
			if got := strings.Contains(out, "level=WARN") && strings.Contains(out, "site="+siteA) && strings.Contains(out, "service=db"); got != c.want {
				t.Errorf("logged: %v, want %v: %s", got, c.want, out)
			}
			if strings.Contains(out, "service=app") {
				t.Errorf("the app is logged as well: %s", out)
			}
		})
	}
}

// The containers are gone by the time they are made again. Whatever goes wrong
// from there on must leave a project that is started again by itself.
func TestAProjectComesBackWhenItsRenewalFailsAfterTheStop(t *testing.T) {
	setup := func(t *testing.T) (*rig, func()) {
		r := newRig(t)
		now := time.Now()
		r.m.now = func() time.Time { return now }
		r.running(t, map[string]string{siteA: example})
		r.m.fullScan(context.Background())
		return r, func() {
			t.Helper()
			for range 3 {
				now = now.Add(5 * time.Minute)
				r.reconcile(t, siteA, false)
				r.m.fullScan(context.Background())
			}
			if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
				t.Errorf("15 minutes later: status %s, message %q, %d containers", st.Status, st.Message, len(r.eng.containers))
			}
		}
	}
	t.Run("the runtime refuses once", func(t *testing.T) {
		r, runsAgain := setup(t)
		r.eng.createErr = errors.New("engine hiccup")
		r.reconcile(t, siteA, false)
		if st := r.sites.get(siteA).Observed; st.Status == store.ContainerRunning {
			t.Fatal("the runtime was not asked, so this proves nothing")
		}
		r.eng.createErr = nil
		runsAgain()
	})
	t.Run("Sitebin ends while they are made", func(t *testing.T) {
		r, runsAgain := setup(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		stopped := 0
		r.eng.stopHook = func(context.Context, string) { stopped++ }
		r.eng.existsHook = func(context.Context, string) error {
			if stopped < 2 {
				return nil
			}
			cancel()
			return context.Canceled
		}
		r.m.reconcileID(ctx, siteA, false)
		if ctx.Err() == nil {
			t.Fatal("nothing was made after the stop, so this proves nothing")
		}
		r.eng.stopHook, r.eng.existsHook = nil, nil
		runsAgain()
	})
}
