//go:build ee

package containers

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/snapshots"
	"github.com/ittrail/sitebin.io/internal/store"
)

// quotaBook is the host's agent in the tests.
type quotaBook struct {
	mu    sync.Mutex
	set   map[string]fileQuota
	asks  int
	walks int
	err   error
	block chan struct{} // when set, a call that goes through the files waits
}

func (b *quotaBook) SetQuota(ctx context.Context, id string, bytes, entries int64, all bool) error {
	b.mu.Lock()
	block := b.block
	b.mu.Unlock()
	if all && block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.asks++
	if all {
		b.walks++
	}
	if b.err != nil && !errors.Is(b.err, snapshots.ErrQuotaPart) {
		return b.err
	}
	if q := (fileQuota{bytes, entries}); q == (fileQuota{}) {
		delete(b.set, id)
	} else {
		b.set[id] = q
	}
	if all {
		return b.err
	}
	return nil
}

func (b *quotaBook) QuotaSites(context.Context) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.err != nil && !errors.Is(b.err, snapshots.ErrQuotaPart) {
		return nil, b.err
	}
	return slices.Sorted(maps.Keys(b.set)), nil
}

func (b *quotaBook) fail(err error) {
	b.mu.Lock()
	b.err = err
	b.mu.Unlock()
}

func (b *quotaBook) of(id string) fileQuota {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.set[id]
}

func newQuotaRig(t *testing.T) (*rig, *quotaBook) {
	t.Helper()
	b := &quotaBook{set: map[string]fileQuota{}}
	return newRigCfg(t, func(c *Config) { c.Quotas, c.KeepQuotas = b, true }), b
}

// confinedServices are the site's services whose containers have the profile.
func (r *rig) confinedServices(id string) (with, without int) {
	r.eng.mu.Lock()
	defer r.eng.mu.Unlock()
	for _, c := range r.eng.containers {
		if c.body.Labels[labelSite] != id {
			continue
		}
		has := slices.ContainsFunc(c.body.HostConfig.SecurityOpt, func(s string) bool { return strings.HasPrefix(s, "seccomp=") })
		if has != (c.body.Labels[labelConfined] != "") || !slices.Contains(c.body.HostConfig.SecurityOpt, "no-new-privileges:true") {
			return -1, -1
		}
		if has {
			with++
		} else {
			without++
		}
	}
	return with, without
}

func (r *rig) measure() {
	r.m.mu.Lock()
	r.m.lastQuota = time.Time{}
	r.m.mu.Unlock()
	r.m.fullScan(context.Background())
	r.m.setQuotas(context.Background())
}

func TestAProjectStartsWithALimitOnTheFileSystem(t *testing.T) {
	r, b := newQuotaRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	q := b.of(siteA)
	// Above the 1 GB it may use, and above 500,000 files of one block each.
	if want := int64(1<<30 + 1<<30/10 + 500_000*4096); q.bytes != want || q.entries != 550_000 {
		t.Errorf("limit %+v, want %d bytes and 550000 entries", q, want)
	}
	if with, without := r.confinedServices(siteA); with != 2 || without != 0 {
		t.Errorf("%d containers with the profile, %d without", with, without)
	}

	// Another plan is followed, by a stopped project too, and asked for once.
	r.stop(t)
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.MaxBytes = 10 << 30 })
	r.measure()
	if got := b.of(siteA).bytes; got <= 10<<30 {
		t.Errorf("after an upgrade the limit is %d", got)
	}
	asks := b.asks
	r.measure()
	if b.asks != asks {
		t.Errorf("asked %d times more without a change", b.asks-asks)
	}
	// A start asks again: files may have come in between.
	r.start(t)
	if b.asks != asks+1 {
		t.Errorf("a start asked %d times", b.asks-asks)
	}

	// No container site any more: no limit.
	r.sites.mu.Lock()
	delete(r.sites.sites, siteA)
	r.sites.mu.Unlock()
	r.measure()
	if q := b.of(siteA); q != (fileQuota{}) {
		t.Errorf("a site without a project keeps the limit %+v", q)
	}
}

func TestAPlanWithoutALimitHasNoneOnTheFileSystem(t *testing.T) {
	r, b := newQuotaRig(t)
	r.sites.add(siteA, "acct", example)
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.MaxBytes = 0 })
	r.reconcile(t, siteA, true)
	if q := b.of(siteA); q != (fileQuota{}) || b.asks != 1 {
		t.Errorf("limit %+v after %d calls", q, b.asks)
	}
	if with, without := r.confinedServices(siteA); with != 0 || without != 2 {
		t.Errorf("%d containers with the profile, %d without", with, without)
	}
}

// Without the setting nothing changes, and a project whose agent does not
// answer starts all the same, with the profile.
func TestProjectsStartWithoutTheAgent(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if with, without := r.confinedServices(siteA); with != 0 || without != 2 {
		t.Errorf("off: %d containers with the profile, %d without", with, without)
	}

	r, b := newQuotaRig(t)
	b.err = errors.New("the agent is away")
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Errorf("state %+v", st)
	}
	if with, _ := r.confinedServices(siteA); with != 2 {
		t.Errorf("%d containers with the profile, want 2", with)
	}
	b.fail(nil)
	r.measure()
	if b.of(siteA).bytes == 0 {
		t.Error("the limit was not set once the agent was back")
	}
}

// Switching it on creates each running project with a limit again, once.
func TestRunningProjectsGetTheProfile(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	b := &quotaBook{set: map[string]fileQuota{}}
	r.m.cfg.Quotas, r.m.cfg.KeepQuotas = b, true
	before := r.ids(siteA)
	r.m.fullScan(context.Background())
	r.reconcile(t, siteA, false)
	after := r.ids(siteA)
	if with, without := r.confinedServices(siteA); with != 2 || without != 0 || after["app"] == before["app"] {
		t.Errorf("%d containers with the profile, %d without", with, without)
	}
	r.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	r.m.fullScan(context.Background())
	r.reconcile(t, siteA, false)
	if !same(after, r.ids(siteA)) {
		t.Error("it was created again a second time")
	}
}

// A node that does not run projects keeps no limits: the writer decides what
// fits.
func TestAFollowerKeepsNoLimits(t *testing.T) {
	var writer atomic.Bool
	b := &quotaBook{set: map[string]fileQuota{siteA: {1, 1}}}
	r := newRigCfg(t, func(c *Config) { c.Quotas, c.KeepQuotas, c.Writer = b, true, writer.Load })
	r.sites.add(siteA, "acct", example)
	r.runUntil(t, func() bool { return b.of(siteA) == fileQuota{} })
}

// A node's copy of a database is put among the site's files whatever the limit
// is. Nothing runs before that, and the start after it sets the limit again.
func TestADatabaseIsTakenOverWithoutALimit(t *testing.T) {
	b := &quotaBook{set: map[string]fileQuota{}}
	dir := t.TempDir()
	r := newRigCfg(t, func(c *Config) { c.Quotas, c.KeepQuotas, c.Node = b, true, "n1" })
	r.m.dataDir = dir
	if err := os.MkdirAll(filepath.Join(dir, "cluster", "node"), 0o700); err != nil {
		t.Fatal(err)
	}
	r.sites.add(siteA, "acct", example)
	set := func(want bool) {
		t.Helper()
		if err := r.m.setQuota(t.Context(), siteA, false); err != nil {
			t.Fatal(err)
		}
		if got := b.of(siteA); (got != fileQuota{}) != want {
			t.Errorf("limit %+v, want one: %v", got, want)
		}
	}
	set(true)
	rec := dbreplica.Record{Folder: "db", Service: "db", Data: "d-0123abcd", Use: dbreplica.UseReplica, Exclude: true,
		State: dbreplica.Replicating, Since: time.Now()}
	if _, err := dbreplica.Save(dir, siteA, rec); err != nil {
		t.Fatal(err)
	}
	set(false)
	if err := dbreplica.RemoveRecord(dir, siteA, "db"); err != nil {
		t.Fatal(err)
	}
	set(true)
	// What cannot be read decides nothing.
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(dbreplica.Dir), siteA, "db", "state.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	set(true)
}

// The agent of a follower may start after Sitebin.
func TestAFollowerAsksUntilTheAgentAnswers(t *testing.T) {
	b := &quotaBook{set: map[string]fileQuota{siteA: {1, 1}, siteB: {1, 1}}, err: errors.New("the agent is away")}
	r := newRigCfg(t, func(c *Config) { c.Quotas, c.KeepQuotas, c.Writer = b, true, func() bool { return false } })
	if r.m.setQuotas(context.Background()) == nil {
		t.Error("done, though the agent was away")
	}
	b.fail(nil)
	if err := r.m.setQuotas(context.Background()); err != nil || len(b.set) != 0 {
		t.Errorf("left: %v", b.set)
	}
}

// After a boot of the host Sitebin is up before the agent: it waits for it, and
// says nothing of a limit that is there a moment later.
func TestAnAgentThatStartsAfterSitebin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, b := newQuotaRig(t)
		r.sites.add(siteA, "acct", example)
		r.sites.add(siteB, "acct", example)
		b.fail(snapshots.ErrNoAgent)
		ctx, cancel := context.WithCancel(context.Background())
		log := logged(func() {
			go r.m.quotaLoop(ctx)
			time.Sleep(20 * time.Second)
			b.fail(nil)
			time.Sleep(agentAgain)
			synctest.Wait()
			cancel()
			synctest.Wait()
		})
		if (b.of(siteA) == fileQuota{}) || (b.of(siteB) == fileQuota{}) {
			t.Errorf("limits %v, want one for each site", b.set)
		}
		if b.asks != 2 {
			t.Errorf("the agent was asked for %d limits, want 2: none before it is there", b.asks)
		}
		if log != "" {
			t.Errorf("logged:\n%s", log)
		}
	})
}

// One that stays away is named once, not once for every project, and is asked
// again and again.
func TestAnAgentThatStaysAway(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, b := newQuotaRig(t)
		r.sites.add(siteA, "acct", example)
		r.sites.add(siteB, "acct", example)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		named := func(d time.Duration) int {
			log := logged(func() { time.Sleep(d); synctest.Wait() })
			if n := strings.Count(log, "the host's agent does not answer"); n == strings.Count(log, "\n") {
				return n
			}
			t.Errorf("logged:\n%s", log)
			return -1
		}
		b.fail(snapshots.ErrNoAgent)
		go r.m.quotaLoop(ctx)
		if n := named(agentTries*agentAgain - time.Second); n != 0 {
			t.Errorf("named %d times while it may still be starting", n)
		}
		if n := named(time.Hour); n != 1 {
			t.Errorf("named %d times in an hour, want once", n)
		}
		b.fail(nil)
		if n := named(retryAfter); n != 0 || (b.of(siteA) == fileQuota{}) {
			t.Errorf("back again: named %d times, limits %v", n, b.set)
		}
		b.fail(snapshots.ErrNoAgent)
		if n := named(time.Hour); n != 1 {
			t.Errorf("gone again: named %d times in an hour, want once", n)
		}
	})
}

// With the setting off again, what it set goes, and nothing else is asked for.
func TestSwitchingItOffTakesTheLimitsAway(t *testing.T) {
	b := &quotaBook{set: map[string]fileQuota{siteA: {1, 1}, siteB: {1, 1}}}
	r := newRigCfg(t, func(c *Config) { c.Quotas = b })
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.m.quotaLoop(context.Background()) // ends by itself
	if len(b.set) != 0 || b.walks != 0 {
		t.Errorf("left %v after %d walks", b.set, b.walks)
	}
	if with, without := r.confinedServices(siteA); with != 0 || without != 2 {
		t.Errorf("%d containers with the profile, %d without", with, without)
	}
	for _, err := range []error{snapshots.ErrNoQuota, snapshots.ErrNotFound} {
		b.fail(err)
		if r.m.setQuotas(context.Background()) != nil {
			t.Errorf("%v: asked again and again", err)
		}
	}
}

// What cannot be counted would have no limit: such a project does not start.
func TestAProjectWhoseFilesCannotBeCountedDoesNotStart(t *testing.T) {
	r, b := newQuotaRig(t)
	b.fail(snapshots.ErrQuotaPart)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerError || !strings.Contains(st.Message, "cannot all be counted") {
		t.Errorf("state %+v", st)
	}
	if with, without := r.confinedServices(siteA); with+without != 0 {
		t.Errorf("%d containers", with+without)
	}
	b.fail(nil)
	r.start(t)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Errorf("after the files were put right: %+v", st)
	}
}

// One site whose files take long to go through holds up no other one, nor the
// measurement, and is gone through once for each start.
func TestALongWalkHoldsUpNobodyElse(t *testing.T) {
	r, b := newQuotaRig(t)
	r.sites.add(siteA, "acct", example)
	b.block = make(chan struct{})
	started := make(chan struct{})
	go func() { r.m.setQuota(context.Background(), siteA, true); close(started) }()
	for {
		r.m.mu.Lock()
		s := r.m.quotas[siteA]
		r.m.mu.Unlock()
		if s != nil && len(s.turn) == 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	r.m.mu.Lock()
	r.m.lastQuota = time.Time{}
	r.m.mu.Unlock()
	r.m.enforceStorage(context.Background())
	b.mu.Lock()
	b.set[siteB] = fileQuota{1, 1}
	b.mu.Unlock()
	if err := r.m.setQuota(context.Background(), siteB, false); err != nil || b.of(siteB) != (fileQuota{}) {
		t.Errorf("the other site: %v, %+v", err, b.of(siteB))
	}
	close(b.block)
	<-started
	walks := b.walks
	r.m.setQuotas(context.Background())
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.MaxBytes = 10 << 30 })
	r.m.setQuotas(context.Background())
	if b.walks != walks || b.of(siteA).bytes <= 10<<30 {
		t.Errorf("%d walks more for a running project, limit %+v", b.walks-walks, b.of(siteA))
	}
}

func TestSeccompProfile(t *testing.T) {
	s, err := seccompProfile()
	if err != nil {
		t.Fatal(err)
	}
	var p struct {
		DefaultAction string
		Syscalls      []struct {
			Names  []string
			Action string
			Args   []struct {
				Index           int
				Value, ValueTwo uint64
				Op              string
			}
		}
	}
	if err := json.Unmarshal([]byte(strings.TrimPrefix(s, "seccomp=")), &p); err != nil {
		t.Fatal(err)
	}
	allowed := func(req uint64) bool {
		for _, r := range p.Syscalls {
			if !slices.Contains(r.Names, "ioctl") {
				continue
			}
			if len(r.Names) != 1 || r.Action != "SCMP_ACT_ALLOW" || len(r.Args) != 1 || r.Args[0].Index != 1 || r.Args[0].Op != "SCMP_CMP_MASKED_EQ" {
				t.Fatalf("a rule for ioctl: %+v", r)
			}
			if req&r.Args[0].Value == r.Args[0].ValueTwo {
				return true
			}
		}
		return false
	}
	for _, req := range refusedIoctls {
		for _, high := range []uint64{0, 1 << 32, 0xffffffff << 32} {
			if allowed(uint64(req) | high) {
				t.Errorf("%#x is allowed", uint64(req)|high)
			}
		}
		for bit := range 32 { // the closest neighbours
			if !allowed(uint64(req ^ 1<<bit)) {
				t.Errorf("%#x is refused", req^1<<bit)
			}
		}
	}
	for _, req := range []uint64{0, 0x5401, 0x5413, 0x541b, 0x5421, 0x801c581f, 0x80086601, 0x40049409, 0xffffffff} {
		if !allowed(req) {
			t.Errorf("%#x is refused", req)
		}
	}
	if p.DefaultAction != "SCMP_ACT_ERRNO" || strings.Contains(s, "file_setattr") {
		t.Errorf("default %s, or file_setattr is named", p.DefaultAction)
	}
}
