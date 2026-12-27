//go:build ee

package containers

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// ---- a fake Docker Engine ----

type fakeContainer struct {
	id, name string
	body     CreateBody
	state    string
	nets     []string
	// own are the volumes Docker made for it, by path: an image's data path
	// nothing was mounted at.
	own  map[string]string
	exit int // its exit code
}

type fakeEngine struct {
	mu         sync.Mutex
	seq        int
	containers map[string]*fakeContainer // by name
	networks   map[string]map[string]string
	netOpts    map[string]map[string]string
	internal   map[string]bool
	attached   map[string][]string // network -> containers
	images     map[string]bool
	pulled     []string
	created    int
	createErr  error
	createErrs map[string]error // by container name
	pingErr    error
	mounts     []struct{ Type, Name, Source, Destination string }
	hostMounts []Mount  // what an inspection names as HostConfig.Mounts
	updates    []string // the container names ContainerUpdate changed
	updateErr  error
	info       EngineInfo
	infoErr    error
	ifnames    map[string]string   // "network|container" -> the interface name asked for
	aliases    map[string][]string // "network|container" -> the names it was attached under
	stats      map[string]Stats    // by container name
	statsErr   map[string]error
	selfNets   map[string]Endpoint // what an inspection names as networks
	selfName   string              // what an inspection names as the container
	removeErr  map[string]error    // by container name: ContainerRemove fails
	stops      []stopped           // the calls of ContainerStop
	// stopHook runs before a stop, outside the lock.
	stopHook func(ctx context.Context, name string)
	listErr  error // ContainerList fails
	// listHook runs before ContainerList answers, outside the lock.
	listHook func()
	// lists records every listing's filter ("containers <labels>" or
	// "networks <labels>"). The fake answers EVERY object whatever the
	// filter, so the code under test is what drops another site's, another
	// node's and a foreign object.
	lists []string
	// pullHook runs before a pull, outside the lock: a test blocks a pull
	// in it, or fails one.
	pullHook func(ctx context.Context, repo string) error
	// removeHook runs before a container's removal (by name), outside the
	// lock: a test blocks a removal in it, or fails one.
	removeHook func(ctx context.Context, name string) error
	// waitHook is what a container did until its end, and its exit code.
	waitHook func(ctx context.Context, c fakeContainer) (int, error)
	// existsHook runs before an image check, outside the lock.
	existsHook func(ctx context.Context, ref string) error
	// importHook is what a container that is not restarted does, and how it
	// ends: a database's rebuild. Asked once a container, on its first
	// inspection, outside the lock; "" as the status is that it still runs.
	importHook func(name string, body CreateBody) ContainerState
	volumes    map[string]bool // the volumes Docker made that are still there
	inspectErr error           // ContainerInspect fails for a project's container
}

// listedSite reports whether a listing since the last resetLists filtered
// on the site: what tearing it down or resolving its networks does first.
func (f *fakeEngine) listedSite(site string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.lists, func(l string) bool { return strings.Contains(l, labelSite+"="+site) })
}

func (f *fakeEngine) setState(name, state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.containers[name].state = state
}

func (f *fakeEngine) resetLists() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = nil
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{
		containers: map[string]*fakeContainer{}, networks: map[string]map[string]string{},
		netOpts: map[string]map[string]string{}, internal: map[string]bool{},
		attached: map[string][]string{}, images: map[string]bool{}, ifnames: map[string]string{}, aliases: map[string][]string{},
		stats: map[string]Stats{}, statsErr: map[string]error{}, removeErr: map[string]error{},
		mounts: []struct{ Type, Name, Source, Destination string }{{"bind", "", "/srv/sitebin/data", "/data"}},
	}
}

func (f *fakeEngine) Ping(context.Context) error { return f.pingErr }
func (f *fakeEngine) ImageExists(ctx context.Context, ref string) (bool, error) {
	f.mu.Lock()
	hook := f.existsHook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, ref); err != nil {
			return false, err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.images[ref], nil
}

// Pull, like every call that changes something, fails on an ended context,
// as the Engine's client does.
func (f *fakeEngine) Pull(ctx context.Context, repo, digest string) error {
	f.mu.Lock()
	hook := f.pullHook
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, repo); err != nil {
			return err
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.images[repo+"@"+digest] = true
	f.pulled = append(f.pulled, repo)
	return nil
}

// ContainerList answers every container, whatever the filter (see lists).
func (f *fakeEngine) ContainerList(_ context.Context, labels ...string) ([]ContainerSummary, error) {
	f.mu.Lock()
	hook := f.listHook
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = append(f.lists, "containers "+strings.Join(labels, " "))
	if f.listErr != nil {
		return nil, f.listErr
	}
	var out []ContainerSummary
	for _, c := range f.containers {
		out = append(out, ContainerSummary{ID: c.id, Names: []string{"/" + c.name}, State: c.state, Labels: maps.Clone(c.body.Labels)})
	}
	return out, nil
}
func (f *fakeEngine) ContainerCreate(ctx context.Context, name string, body CreateBody) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := cmp.Or(f.createErr, f.createErrs[name]); err != nil {
		return "", err
	}
	if _, ok := f.containers[name]; ok {
		return "", &engineError{409, "name in use"}
	}
	f.seq++
	f.created++
	c := &fakeContainer{id: fmt.Sprintf("c%d", f.seq), name: name, body: body, state: "created", nets: []string{body.HostConfig.NetworkMode}}
	f.containers[name] = c
	return c.id, nil
}
func (f *fakeEngine) byID(id string) *fakeContainer {
	for _, c := range f.containers {
		if c.id == id || c.name == id {
			return c
		}
	}
	return nil
}
func (f *fakeEngine) ContainerUpdate(_ context.Context, id string, r Resources) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.byID(id)
	if c == nil {
		return &engineError{404, "No such container: " + id}
	}
	if f.updateErr != nil {
		return f.updateErr
	}
	f.updates = append(f.updates, c.name)
	hc := &c.body.HostConfig
	hc.Memory, hc.MemorySwap, hc.NanoCpus, hc.PidsLimit = r.Memory, r.MemorySwap, r.NanoCpus, r.PidsLimit
	return nil
}
func (f *fakeEngine) Info(context.Context) (EngineInfo, error) { return f.info, f.infoErr }
func (f *fakeEngine) ContainerStats(_ context.Context, id string) (Stats, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.byID(id)
	if c == nil {
		return Stats{}, &engineError{404, "No such container: " + id}
	}
	if err := f.statsErr[c.name]; err != nil {
		return Stats{}, err
	}
	return f.stats[c.name], nil
}

// ContainerWait looks every millisecond: a test sets a state without a word to
// anyone. Every container ends with 0. One that is no service's and no
// replica's, a helper, does so at once, or as waitHook says.
func (f *fakeEngine) ContainerWait(ctx context.Context, id string) (int, error) {
	for {
		f.mu.Lock()
		var seen fakeContainer
		c, hook := f.byID(id), f.waitHook
		if c != nil {
			seen = *c
		}
		f.mu.Unlock()
		running := seen.state == "running"
		switch {
		case c == nil:
			return -1, &engineError{404, "No such container: " + id}
		case seen.body.Labels[labelService] != "" && !running:
			return 0, nil
		case seen.body.Labels[labelService] != "":
		case !running:
			return -1, errors.New("waited for a container nobody started")
		case hook != nil:
			return hook(ctx, seen)
		default:
			return 0, nil
		}
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(time.Millisecond):
		}
	}
}
func (f *fakeEngine) ContainerStart(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	f.byID(id).state = "running"
	return nil
}

// stopped is one call of ContainerStop.
type stopped struct {
	name  string
	grace time.Duration
}

func (f *fakeEngine) ContainerStop(ctx context.Context, id string, grace time.Duration) error {
	f.mu.Lock()
	hook, name := f.stopHook, id
	if c := f.byID(id); c != nil {
		name = c.name
	}
	f.mu.Unlock()
	if hook != nil {
		hook(ctx, name)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	c := f.byID(id)
	if c == nil {
		return nil // as the client answers for one that is gone
	}
	if alive(ContainerSummary{State: c.state}) {
		c.state = "exited"
	}
	f.stops = append(f.stops, stopped{name, grace})
	return nil
}

// ContainerRemove detaches the container from every network, and removes the
// volumes Docker made for it, as the Engine does.
func (f *fakeEngine) ContainerRemove(ctx context.Context, id string) error {
	return f.remove(ctx, id, false)
}
func (f *fakeEngine) ContainerRemoveKeepingVolumes(ctx context.Context, id string) error {
	return f.remove(ctx, id, true)
}
func (f *fakeEngine) remove(ctx context.Context, id string, keep bool) error {
	f.mu.Lock()
	hook, name := f.removeHook, id
	if c := f.byID(id); c != nil {
		name = c.name
	}
	f.mu.Unlock()
	if hook != nil {
		if err := hook(ctx, name); err != nil {
			return err
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if c := f.byID(id); c != nil {
		if err := f.removeErr[c.name]; err != nil {
			return err
		}
		delete(f.containers, c.name)
		for _, v := range c.own {
			if !keep {
				delete(f.volumes, v)
			}
		}
		for n, on := range f.attached {
			f.attached[n] = slices.DeleteFunc(on, func(x string) bool { return x == c.id })
			delete(f.aliases, n+"|"+c.id)
		}
	}
	return nil
}
func (f *fakeEngine) ContainerInspect(ctx context.Context, id string) (Inspect, error) {
	in := Inspect{ID: "self-" + id, Name: f.selfName, Image: "sha256:self"}
	f.mu.Lock()
	c, hook := f.byID(id), f.importHook
	if c != nil && c.body.HostConfig.RestartPolicy.Name != "no" {
		defer f.mu.Unlock()
		return f.inspectProject(c)
	}
	f.mu.Unlock()
	if c != nil {
		if err := ctx.Err(); err != nil {
			return Inspect{}, err
		}
		in.State = ContainerState{Status: "running", Running: true}
		if hook != nil {
			if st := hook(c.name, c.body); st.Status != "" {
				in.State = st
			}
		}
		return in, nil
	}
	in.NetworkSettings.Networks = f.selfNets
	for _, m := range f.mounts {
		in.Mounts = append(in.Mounts, struct {
			Type        string `json:"Type"`
			Name        string `json:"Name"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
		}{m.Type, m.Name, m.Source, m.Destination})
	}
	in.HostConfig.Mounts = f.hostMounts
	return in, nil
}

// inspectProject is the inspection of a project's container.
func (f *fakeEngine) inspectProject(c *fakeContainer) (Inspect, error) {
	if f.inspectErr != nil {
		return Inspect{}, f.inspectErr
	}
	var in Inspect
	in.ID, in.Name = c.id, "/"+c.name
	in.Config.Image, in.Config.Env = c.body.Image, c.body.Env
	in.State.ExitCode = c.exit
	in.HostConfig.Mounts = c.body.HostConfig.Mounts
	mount := func(kind, name, at string) {
		in.Mounts = append(in.Mounts, struct {
			Type        string `json:"Type"`
			Name        string `json:"Name"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
		}{kind, name, "", at})
	}
	for _, m := range c.body.HostConfig.Mounts {
		mount(m.Type, m.Source, m.Target)
	}
	for at, v := range c.own {
		mount("volume", v, at)
	}
	return in, nil
}
func (f *fakeEngine) ContainerLogs(_ context.Context, id string, _ int) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.byID(id) == nil {
		return "", &engineError{404, "no such container"}
	}
	return "log of " + id, nil
}

// NetworkList answers every network, whatever the filter (see lists).
func (f *fakeEngine) NetworkList(_ context.Context, labels ...string) ([]NetworkSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lists = append(f.lists, "networks "+strings.Join(labels, " "))
	var out []NetworkSummary
	for n, l := range f.networks {
		out = append(out, NetworkSummary{ID: n, Name: n, Labels: l})
	}
	return out, nil
}
func (f *fakeEngine) NetworkExists(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.networks[name]
	return ok, nil
}
func (f *fakeEngine) NetworkCreate(ctx context.Context, name string, internal bool, labels, options map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	f.networks[name], f.internal[name], f.netOpts[name] = labels, internal, options
	return nil
}

// NetworkRemove refuses a network something is still attached to, as the
// Engine does.
func (f *fakeEngine) NetworkRemove(_ context.Context, name string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.attached[name]) > 0 {
		return &engineError{403, "error while removing network: network " + name + " has active endpoints"}
	}
	delete(f.networks, name)
	delete(f.attached, name)
	return nil
}
func (f *fakeEngine) NetworkConnect(ctx context.Context, network, container string, ifname string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	f.ifnames[network+"|"+container] = ifname
	if _, ok := f.networks[network]; !ok {
		return &engineError{404, "no such network"}
	}
	if !slices.Contains(f.attached[network], container) {
		f.attached[network] = append(f.attached[network], container)
	}
	return nil
}

// NetworkConnectAs leaves one that has the names alone, and attaches one that
// lacks a name again, as the client does.
func (f *fakeEngine) NetworkConnectAs(ctx context.Context, network, container string, aliases ...string) error {
	if err := f.NetworkConnect(ctx, network, container, ""); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := network + "|" + container
	if slices.ContainsFunc(aliases, func(a string) bool { return !slices.Contains(f.aliases[key], a) }) {
		f.aliases[key] = aliases
	}
	return nil
}
func (f *fakeEngine) NetworkDisconnect(_ context.Context, network, container string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attached[network] = slices.DeleteFunc(f.attached[network], func(c string) bool { return c == container })
	delete(f.aliases, network+"|"+container)
	return nil
}

// ---- a fake core ----

type fakeSites struct {
	mu        sync.Mutex
	sites     map[string]*ext.ContainerSite
	bytes     map[string]int64
	gitBytes  map[string]int64
	uncounted map[string]string // why Info's bytes are not all, by site
	endpoints map[string][]string
	// mountPoints are the folders PrepareMountPoint was asked for, in volume
	// and path; mountPointErr fails it.
	mountPoints   []string
	mountPointErr func(at string) error
	listErr       error                                  // ContainerSites fails
	onSet         func(id string, st ext.ContainerState) // after each recorded state, outside the lock
	onGet         func(id string)                        // before ContainerSite answers, outside the lock
	setErr        error                                  // SetContainerState fails
	getErr        error                                  // ContainerSite fails for a site that is there
	unlisted      map[string]bool                        // not in ContainerSites
	onInfo        func(id string)                        // before Info answers, outside the lock
	entries       map[string]int                         // how many files and folders Info counts, by site
	infoGone      bool                                   // Info has no answer
	onList        func()                                 // after ContainerSites read the sites, outside the lock
	links         map[string]int                         // links at the top of a site's files, which SetAsideLinks takes away
	asked         []string                               // the sites it was asked for, in order
}

func newFakeSites() *fakeSites {
	return &fakeSites{sites: map[string]*ext.ContainerSite{}, bytes: map[string]int64{}, gitBytes: map[string]int64{}, entries: map[string]int{}, uncounted: map[string]string{}, endpoints: map[string][]string{}}
}

func (s *fakeSites) synced(id string) ([]string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.endpoints[id]
	return e, ok
}

func (s *fakeSites) add(id, owner, compose string) *ext.ContainerSite {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs := &ext.ContainerSite{ViewID: id, Owner: owner, Container: true, Enabled: true, Compose: []byte(compose), MaxBytes: 1 << 30}
	s.sites[id] = cs
	return cs
}
func (s *fakeSites) update(id string, fn func(*ext.ContainerSite)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s.sites[id])
}
func (s *fakeSites) get(id string) ext.ContainerSite {
	s.mu.Lock()
	defer s.mu.Unlock()
	return asStored(*s.sites[id])
}

// asStored is cs with a list of services of its own: the core reads a site's
// record from its file for every answer, so nobody shares one.
func asStored(cs ext.ContainerSite) ext.ContainerSite {
	cs.Observed.Services = slices.Clone(cs.Observed.Services)
	cs.Observed.Notes = slices.Clone(cs.Observed.Notes)
	return cs
}

// ContainerSites answers every site, also one not in container mode, which
// the real one leaves out: the code under test is what drops it.
func (s *fakeSites) ContainerSites() ([]ext.ContainerSite, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.listErr != nil {
		return nil, s.listErr
	}
	var out []ext.ContainerSite
	for id, cs := range s.sites {
		if !s.unlisted[id] {
			out = append(out, asRead(*cs))
		}
	}
	if onList := s.onList; onList != nil {
		s.mu.Unlock()
		defer s.mu.Lock() // the deferred unlock's
		onList()
	}
	return out, nil
}

// asRead is a site as the core answers it: a record without RanHash has the
// applied hash for it, if anything ever ran (store.ContainerMeta.RanWith).
func asRead(cs ext.ContainerSite) ext.ContainerSite {
	if cs.Observed.RanHash == "" && !cs.Observed.AppliedAt.IsZero() {
		cs.Observed.RanHash = cs.Observed.AppliedHash
	}
	return asStored(cs)
}
func (s *fakeSites) remove(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.sites, id)
}
func (s *fakeSites) ContainerSite(id string) (ext.ContainerSite, error) {
	s.mu.Lock()
	onGet := s.onGet
	s.mu.Unlock()
	if onGet != nil {
		onGet(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.sites[id]
	if !ok {
		return ext.ContainerSite{}, fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if s.getErr != nil {
		return ext.ContainerSite{}, s.getErr
	}
	return asRead(*cs), nil
}
func (s *fakeSites) SetAsideLinks(id string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, id)
	n := s.links[id]
	delete(s.links, id)
	return n, nil
}
func (s *fakeSites) PrepareVolume(id, folder string) (string, error) {
	if !store.ValidVolumeFolder(folder) {
		return "", store.ErrBadPath
	}
	return "sites/" + id + "/files/" + folder, nil
}
func (s *fakeSites) PrepareMountPoint(id, folder, sub string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mountPoints = append(s.mountPoints, folder+" "+sub)
	if s.mountPointErr != nil {
		return s.mountPointErr(folder + " " + sub)
	}
	return nil
}

// The operations on a folder as a whole move nothing: there are no files here.
func (s *fakeSites) ReplaceVolume(string, string, string, string) error { return nil }
func (s *fakeSites) CheckVolumeCopy(string, string, string) error       { return nil }
func (s *fakeSites) ReserveVolume(string, string) error                 { return nil }
func (s *fakeSites) TakeVolume(string, string, string) error            { return nil }

func (s *fakeSites) SetContainerState(id string, st ext.ContainerState) error {
	s.mu.Lock()
	cs, ok := s.sites[id]
	if !ok {
		s.mu.Unlock()
		return ext.ErrSiteGone
	}
	if err := s.setErr; err != nil {
		s.mu.Unlock()
		return err
	}
	cs.Observed = st
	*cs = asStored(*cs)
	onSet := s.onSet
	s.mu.Unlock()
	if onSet != nil {
		onSet(id, st)
	}
	return nil
}
func (s *fakeSites) ClaimZone(string, string) (ext.ZoneInfo, bool, error) {
	return ext.ZoneInfo{}, false, nil
}
func (s *fakeSites) Zones(string) ([]ext.ZoneInfo, error) { return nil, nil }
func (s *fakeSites) ReleaseZone(string, string) error     { return nil }
func (s *fakeSites) ReleaseZones(string) error            { return nil }
func (s *fakeSites) SyncContainerEndpoints(id string, e []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.endpoints[id] = e
	return nil
}
func (s *fakeSites) SetContainerLimits(id string, l map[string]ext.ContainerLimits) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	cs, ok := s.sites[id]
	if !ok {
		return ext.ErrSiteGone
	}
	cs.Limits = l
	return nil
}

// RestartContainers and RestartContainerSites move the restart sequence as
// the core does, for every site that should run (wanted) or the named ones.
func (s *fakeSites) RestartContainers() (int, error) {
	s.mu.Lock()
	ids := make([]string, 0, len(s.sites))
	for id := range s.sites {
		ids = append(ids, id)
	}
	s.mu.Unlock()
	return s.RestartContainerSites(ids)
}
func (s *fakeSites) RestartContainerSites(ids []string) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, id := range ids {
		if cs, ok := s.sites[id]; ok && wanted(*cs) {
			cs.RestartSeq++
			n++
		}
	}
	return n, nil
}
func (s *fakeSites) Info(id string) (ext.SiteInfo, bool) {
	s.mu.Lock()
	onInfo := s.onInfo
	s.mu.Unlock()
	if onInfo != nil {
		onInfo(id)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return ext.SiteInfo{ViewID: id, Bytes: s.bytes[id], GitBytes: s.gitBytes[id], Entries: s.entries[id], Uncounted: s.uncounted[id]}, !s.infoGone
}
func (s *fakeSites) All() ([]ext.SiteInfo, error)              { return nil, nil }
func (s *fakeSites) SetExpiry(string, *time.Time) error        { return nil }
func (s *fakeSites) RotateEditPassword(string) (string, error) { return "", nil }
func (s *fakeSites) SetName(string, string) error              { return nil }
func (s *fakeSites) UpdateTags(string, func([]string) ([]string, error)) error {
	return nil
}
func (s *fakeSites) Delete(string) error                      { return nil }
func (s *fakeSites) ForceDelete(string) error                 { return nil }
func (s *fakeSites) SetLock(string, *ext.SiteLock) error      { return nil }
func (s *fakeSites) ReleaseLock(string, string) (bool, error) { return false, nil }
func (s *fakeSites) SetHold(string, *ext.LockHold) error      { return nil }
func (s *fakeSites) ClearFindings(string, string) error       { return nil }
func (s *fakeSites) Reports() ([]ext.AbuseReport, error)      { return nil, nil }
func (s *fakeSites) ApplyQuota(string, ext.CreateGrant) error { return nil }
func (s *fakeSites) CustomDomainCount() (int, error)          { return 0, nil }

// ---- harness ----

type rig struct {
	m      *Manager
	eng    *fakeEngine
	sites  *fakeSites
	caps   map[string]int
	capErr error
	mu     sync.Mutex
}

func newRig(t *testing.T) *rig {
	t.Helper()
	return newRigCfg(t, nil)
}

// newRigCfg is newRig with its configuration changed by edit first.
func newRigCfg(t *testing.T, edit func(*Config)) *rig {
	t.Helper()
	r := &rig{eng: newFakeEngine(), sites: newFakeSites(), caps: map[string]int{"acct": 20}}
	cfg := Config{DockerHost: "unix:///x", DataDir: "/data", Self: "sitebin", MemoryMB: 512, CPUs: 0.5, Pids: 256}
	if edit != nil {
		edit(&cfg)
	}
	r.m = newManager(cfg, r.eng, r.sites, func(owner string) (int, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.capErr != nil {
			return 0, r.capErr
		}
		return r.caps[owner], nil
	})
	// DataDir is /data, which is what the fake mounts; the saved defaults go
	// to a directory of the test's own.
	r.m.limits = NewLimitBook(t.TempDir(), r.m.limits.Env())
	if !r.m.setup(context.Background()) {
		t.Fatalf("setup: %v", r.m.setupErr)
	}
	return r
}

func (r *rig) reconcile(t *testing.T, id string, kicked bool) {
	t.Helper()
	r.m.reconcileID(context.Background(), id, kicked)
}

const siteA = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
const siteB = "bbbbbbbbbbbbbbbbbbbbbbbbbb"

func TestApplyTheExample(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)

	cs := r.sites.get(siteA)
	if cs.Observed.Status != store.ContainerRunning || cs.Observed.Message != "" {
		t.Fatalf("state = %+v", cs.Observed)
	}
	if len(cs.Observed.Services) != 2 || cs.Observed.Services[0].Host != "sb-"+siteA+"-app.sb-"+siteA {
		t.Fatalf("services = %+v", cs.Observed.Services)
	}
	if cs.Observed.AppliedHash == "" || cs.Observed.AppliedAt.IsZero() {
		t.Error("applied markers missing")
	}
	if got, _ := r.sites.synced(siteA); strings.Join(got, ",") != "app:3000,app:3001" {
		t.Errorf("endpoints synced = %v", got)
	}
	if p := cs.Observed.Services[0].Ports; len(p) != 2 || p[0] != 3000 {
		t.Errorf("observed ports = %v", p)
	}
	if len(r.eng.pulled) != 2 {
		t.Errorf("pulled = %v", r.eng.pulled)
	}

	app := r.eng.containers["sb-"+siteA+"-app"]
	db := r.eng.containers["sb-"+siteA+"-db"]
	if app == nil || db == nil || app.state != "running" || db.state != "running" {
		t.Fatalf("containers = %+v", r.eng.containers)
	}
	hc := app.body.HostConfig
	if app.body.User != fmt.Sprintf("%d:%d", r.m.uid, r.m.gid) || !hc.ReadonlyRootfs || !slices.Equal(hc.CapDrop, []string{"ALL"}) ||
		!slices.Contains(hc.SecurityOpt, "no-new-privileges:true") || hc.Memory != 512<<20 || hc.MemorySwap != hc.Memory ||
		hc.NanoCpus != 5e8 || hc.PidsLimit != 256 || hc.RestartPolicy.Name != "unless-stopped" || hc.LogConfig.Config["max-size"] != "10m" {
		t.Errorf("app host config = %+v, user %q", hc, app.body.User)
	}
	if len(hc.Mounts) != 1 || hc.Mounts[0].Type != "bind" || hc.Mounts[0].Source != "/srv/sitebin/data/sites/"+siteA+"/files/sitebin-rootfolder-1" || hc.Mounts[0].Target != "/usr/src/app" {
		t.Errorf("app mounts = %+v", hc.Mounts)
	}
	if app.body.WorkingDir != "/usr/src/app" || app.body.Image != catalog["alpine-node-22"].Ref() {
		t.Errorf("app workdir/image = %q %q", app.body.WorkingDir, app.body.Image)
	}
	if !slices.Contains(app.body.Env, "DB_HOST=db") || !slices.Contains(app.body.Env, "HOME=/tmp") {
		t.Errorf("app env = %v", app.body.Env)
	}
	// mysql's data path is mounted, so it is not a tmpfs; its run dir is.
	if _, ok := db.body.HostConfig.Tmpfs["/var/lib/mysql"]; ok {
		t.Error("a mounted data path got a tmpfs over it")
	}
	if _, ok := db.body.HostConfig.Tmpfs["/var/run/mysqld"]; !ok {
		t.Error("mysql has no run dir")
	}
	if db.body.Cmd[0] != "mysqld" {
		t.Errorf("db cmd = %v", db.body.Cmd)
	}

	// Networks: an internal one Sitebin is on, an egress one only app is on.
	net, egress := networkName(siteA), egressName(siteA)
	if !r.eng.internal[net] || r.eng.internal[egress] {
		t.Errorf("internal flags: %v", r.eng.internal)
	}
	if r.eng.netOpts[egress]["com.docker.network.bridge.enable_icc"] != "false" {
		t.Error("egress network allows inter-container traffic")
	}
	if br := r.eng.netOpts[egress]["com.docker.network.bridge.name"]; br != "sbe"+siteA[:12] || len(br) > 15 {
		t.Errorf("egress bridge name = %q: the firewall rule matches sbe+", br)
	}
	if !slices.Contains(r.eng.attached[net], "self-sitebin") {
		t.Errorf("Sitebin not attached: %v", r.eng.attached[net])
	}
	if !slices.Contains(r.eng.attached[egress], app.id) || slices.Contains(r.eng.attached[egress], db.id) {
		t.Errorf("egress attachments = %v", r.eng.attached[egress])
	}
}

// containerIDs are the fake's containers, name to id: the same after a step
// that must not touch a running app.
func (f *fakeEngine) containerIDs() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]string{}
	for n, c := range f.containers {
		out[n] = c.id
	}
	return out
}

// A project recorded before its services' addresses named the network keeps
// running; the first scan records the full ones.
func TestAScanRecordsTheNetworkOfARunningProject(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Observed.Services[0].Host = "sb-" + siteA + "-app"
		cs.Observed.Services[1].Host = "sb-" + siteA + "-db"
	})
	before, was := r.sites.get(siteA).Observed, r.eng.containerIDs()
	reports := 0
	r.sites.onSet = func(string, ext.ContainerState) { reports++ }

	r.m.fullScan(context.Background())
	after := r.sites.get(siteA).Observed
	if after.Services[0].Host != "sb-"+siteA+"-app.sb-"+siteA || after.Services[1].Host != "sb-"+siteA+"-db.sb-"+siteA {
		t.Errorf("services after the scan = %+v", after.Services)
	}
	if !maps.Equal(was, r.eng.containerIDs()) || after.Status != store.ContainerRunning || !after.AppliedAt.Equal(before.AppliedAt) {
		t.Errorf("the scan touched the running app: %v, then %v; %+v", was, r.eng.containerIDs(), after)
	}
	if reports != 1 {
		t.Errorf("%d reports, want 1", reports)
	}
	r.m.fullScan(context.Background())
	if reports != 1 {
		t.Errorf("a second scan reported again (%d)", reports)
	}
}

// A project whose service has a name Sitebin needs does not start: the file
// is refused like any other the owner must fix, and its addresses stay.
func TestAReservedServiceNameIsRefused(t *testing.T) {
	r := newRigCfg(t, func(c *Config) {
		c.DockerHost = "tcp://docker-proxy:2375"
		c.Hosts = func() []string { return []string{"mailer", "https://billing:8443", "smtp.example.com", ""} }
	})
	r.eng.selfName = "/sitebin-1"
	if !r.m.setup(context.Background()) {
		t.Fatal(r.m.setupErr)
	}
	file := func(name string) []byte {
		return []byte("services:\n  " + name + ":\n    image: alpine-node-22\n    http: 3000\n")
	}
	r.sites.add(siteA, "acct", string(file("smtp")))
	r.reconcile(t, siteA, true)
	if obs := r.sites.get(siteA).Observed; obs.Status != store.ContainerRunning {
		t.Fatalf("an ordinary name: %+v", obs)
	}
	for _, name := range []string{"sb-" + siteB + "-a", "sb-web", "docker-proxy", "mailer", "billing", "sitebin-1"} {
		r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = file(name) })
		r.reconcile(t, siteA, false)
		obs := r.sites.get(siteA).Observed
		if obs.Status != store.ContainerError || !strings.Contains(obs.Message, "services."+name+": ") || !strings.Contains(obs.Message, "rename the service") {
			t.Errorf("%s: %s %q", name, obs.Status, obs.Message)
		}
		if obs.AppliedHash != composeHash(r.sites.get(siteA)) {
			t.Errorf("%s: not recorded against the file, so it would be tried again", name)
		}
		if n := len(r.eng.containerIDs()); n != 0 {
			t.Errorf("%s: %d container(s) run", name, n)
		}
		if got, _ := r.sites.synced(siteA); strings.Join(got, ",") != "smtp:3000" {
			t.Errorf("%s: addresses = %v", name, got)
		}
	}
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = file("web") })
	r.reconcile(t, siteA, false)
	if obs := r.sites.get(siteA).Observed; obs.Status != store.ContainerRunning {
		t.Errorf("renamed: %+v", obs)
	}
}

// logBuffer is a log's text: goroutines write it while a test runs.
type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// logged is what fn logs.
func logged(fn func()) string {
	var b logBuffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	defer slog.SetDefault(old)
	fn()
	return b.String()
}

// warnings are a log's WARN lines that name site.
func warnings(log, site string) []string {
	var out []string
	for _, l := range strings.Split(log, "\n") {
		if strings.Contains(l, "level=WARN") && strings.Contains(l, "site="+site) {
			out = append(out, l)
		}
	}
	return out
}

// runUntil runs the manager's loop until ok, then ends it.
func (r *rig) runUntil(t *testing.T, ok func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.m.Run(ctx) }()
	defer func() { cancel(); <-done }()
	for deadline := time.Now().Add(waitFor); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Error("Run did not get there")
			return
		}
	}
}

const mailerFile = "services:\n  mailer:\n    image: alpine-node-22\n    http: 3000\n"

// newMailerRig is a rig whose instance has no host called mailer until
// reserve is called, with one running project whose service is.
func newMailerRig(t *testing.T) (r *rig, reserve func()) {
	t.Helper()
	var reserved atomic.Bool
	r = newRigCfg(t, func(c *Config) { c.Hosts = reservedMailer(&reserved) })
	r.sites.add(siteA, "acct", mailerFile)
	r.reconcile(t, siteA, true)
	r.wantRunning(t, "before the name was reserved")
	return r, func() { reserved.Store(true) }
}

func reservedMailer(on *atomic.Bool) func() []string {
	return func() []string {
		if on.Load() {
			return []string{"mailer"}
		}
		return nil
	}
}

func (r *rig) wantRunning(t *testing.T, when string) {
	t.Helper()
	if obs := r.sites.get(siteA).Observed; obs.Status != store.ContainerRunning || !r.eng.has("sb-"+siteA+"-mailer") {
		t.Errorf("%s: %s %q", when, obs.Status, obs.Message)
	}
}

func (r *rig) wantRefused(t *testing.T, when string) {
	t.Helper()
	obs := r.sites.get(siteA).Observed
	if obs.Status != store.ContainerError || !strings.Contains(obs.Message, "services.mailer: ") || r.eng.has("sb-"+siteA+"-mailer") {
		t.Errorf("%s: %s %q", when, obs.Status, obs.Message)
	}
}

// start is Start, as the core writes it.
func (r *rig) start(t *testing.T) {
	t.Helper()
	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Enabled = true
		cs.RestartSeq++
		cs.Observed.Status, cs.Observed.Message = store.ContainerStarting, ""
	})
	r.reconcile(t, siteA, true)
}

func (r *rig) stop(t *testing.T) {
	t.Helper()
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
	r.reconcile(t, siteA, true)
}

// A compose file that has run is never refused for a name, whatever stopped
// the project since: a name reserved later is the operator's doing.
func TestAFileThatRanIsNotRefusedForAName(t *testing.T) {
	r, reserve := newMailerRig(t)
	reserve()
	// Every state says what ran: Sitebin may end, or hand over, at any.
	ran := r.sites.get(siteA).Observed.RanHash
	r.sites.onSet = func(_ string, st ext.ContainerState) {
		if ran == "" || st.RanHash != ran {
			t.Errorf("recorded as %s %q: ran with %q, want %q", st.Status, st.Message, st.RanHash, ran)
		}
	}

	r.start(t)
	r.wantRunning(t, "started again")

	r.stop(t)
	r.start(t)
	r.wantRunning(t, "stopped and started")

	r.eng.mu.Lock()
	r.eng.createErr = errors.New("no space left on device")
	r.eng.mu.Unlock()
	r.start(t)
	if obs := r.sites.get(siteA).Observed; obs.Status != store.ContainerError || !strings.Contains(obs.Message, "no space left") {
		t.Fatalf("a failing Engine: %+v", obs)
	}
	r.eng.mu.Lock()
	r.eng.createErr = nil
	r.eng.mu.Unlock()
	r.start(t)
	r.wantRunning(t, "after a start that failed")

	r.mu.Lock()
	r.caps["acct"] = 0
	r.mu.Unlock()
	r.start(t)
	if obs := r.sites.get(siteA).Observed; !strings.Contains(obs.Message, "plan") {
		t.Fatalf("a plan without containers: %+v", obs)
	}
	r.mu.Lock()
	r.caps["acct"] = 20
	r.mu.Unlock()
	r.start(t)
	r.wantRunning(t, "after a plan that refused it")

	if err := r.m.teardown(context.Background(), siteA); err != nil {
		t.Fatal(err)
	}
	r.m.fullScan(context.Background())
	r.wantRunning(t, "after its containers were gone")
}

// A changed file is a new one: its names are checked, and no Stop or Start
// gets it past that. The file that ran before still may.
func TestAChangedFileIsRefusedForAName(t *testing.T) {
	r, reserve := newMailerRig(t)
	reserve()

	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Compose = []byte(mailerFile + "    environment:\n      GREETING: hello\n")
	})
	r.reconcile(t, siteA, false)
	r.wantRefused(t, "changed")
	r.start(t)
	r.wantRefused(t, "started again")
	r.stop(t)
	r.start(t)
	r.wantRefused(t, "stopped and started")

	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte(mailerFile) })
	r.reconcile(t, siteA, false)
	r.wantRunning(t, "with the file that ran")
}

// fullHash is a compose file's whole SHA-256, as RanHash has it.
func fullHash(file string) string {
	sum := sha256.Sum256([]byte(file))
	return hex.EncodeToString(sum[:])
}

// Whether a file ran is decided by its whole hash: two files can be made to
// agree in the short one, which only says when to apply again.
func TestTheWholeHashSaysWhichFileRan(t *testing.T) {
	r, reserve := newMailerRig(t)
	obs := r.sites.get(siteA).Observed
	if obs.RanHash != fullHash(mailerFile) {
		t.Errorf("ran with %q, want the whole hash %q", obs.RanHash, fullHash(mailerFile))
	}
	// The applied hash is what older versions recorded: any other, and the
	// update would restart every project.
	if obs.AppliedHash != fullHash(mailerFile)[:16] {
		t.Errorf("applied %q, want %q", obs.AppliedHash, fullHash(mailerFile)[:16])
	}
	reserve()

	// Another file ran, whose hash begins like this one's.
	other := obs.AppliedHash + strings.Repeat("0", 48)
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Observed.RanHash = other })
	r.reconcile(t, siteA, false)
	r.wantRunning(t, "running on")
	if got := r.sites.get(siteA).Observed.RanHash; got != other {
		t.Errorf("a tick made %q of the file that ran", got)
	}
	if log := logged(r.m.warnNames); len(warnings(log, siteA)) != 0 {
		t.Errorf("said to keep the name of a file that did not run: %s", log)
	}
	r.start(t)
	r.wantRefused(t, "another file with the same short hash")
}

// A record from before the whole hash was kept has the short one. It counts,
// and the first tick that finds the project running unchanged, or its next
// start, puts the whole one in its place.
func TestAnOlderRecordGetsTheWholeHash(t *testing.T) {
	old := func(cs *ext.ContainerSite) { cs.Observed.RanHash = "" }
	t.Run("running", func(t *testing.T) {
		r, reserve := newMailerRig(t)
		reserve()
		r.sites.update(siteA, old)
		was, before := r.eng.containerIDs(), r.sites.get(siteA).Observed
		writes := 0
		r.sites.onSet = func(string, ext.ContainerState) { writes++ }
		for range 3 {
			r.reconcile(t, siteA, false)
		}
		after := r.sites.get(siteA).Observed
		if after.RanHash != fullHash(mailerFile) || writes != 1 {
			t.Errorf("after the ticks: ran with %q, %d writes", after.RanHash, writes)
		}
		after.RanHash = before.RanHash
		if !reflect.DeepEqual(after, before) || !maps.Equal(was, r.eng.containerIDs()) {
			t.Errorf("more changed: %+v, was %+v", after, before)
		}
	})
	t.Run("stopped", func(t *testing.T) {
		r, reserve := newMailerRig(t)
		reserve()
		r.stop(t)
		r.sites.update(siteA, old)
		r.start(t)
		r.wantRunning(t, "started")
		if got := r.sites.get(siteA).Observed.RanHash; got != fullHash(mailerFile) {
			t.Errorf("ran with %q", got)
		}
	})
}

// An older version could leave a record that says a project ran, but not
// with which file. A file refused then is not taken for that one later, and
// the project still counts as one that ran.
func TestARefusedFileNeverCountsAsOneThatRan(t *testing.T) {
	for name, hold := range map[string]func(r *rig){
		"refused": func(r *rig) { r.m.reconcileID(context.Background(), siteA, true) },
		"held for its storage": func(r *rig) {
			r.m.holdOff(context.Background(), asRead(r.sites.get(siteA)), "full")
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRigCfg(t, func(c *Config) { c.Hosts = func() []string { return []string{"mailer"} } })
			r.sites.add(siteA, "acct", mailerFile)
			at := time.Now()
			r.sites.update(siteA, func(cs *ext.ContainerSite) {
				cs.Observed = ext.ContainerState{Status: store.ContainerError, Message: "could not start", AppliedAt: at}
			})
			hold(r)
			r.start(t)
			r.wantRefused(t, "started")
			r.start(t)
			r.wantRefused(t, "started again")
			if got := r.sites.get(siteA).Observed; !got.AppliedAt.Equal(at) {
				t.Errorf("last started at %s, want %s: it did run", got.AppliedAt, at)
			}
		})
	}
}

// A restart of Sitebin touches no app for a service's name, and tells the
// operator once which projects keep one.
func TestARestartOfSitebinKeepsARunningName(t *testing.T) {
	r, reserve := newMailerRig(t)
	r.sites.add(siteB, "acct", example)
	r.reconcile(t, siteB, true)
	reserve()
	was := r.eng.containerIDs()

	var on atomic.Bool
	on.Store(true)
	again := newRigCfg(t, func(c *Config) { c.Hosts = reservedMailer(&on) })
	again.eng, again.sites = r.eng, r.sites
	again.m.eng, again.m.sites = r.eng, r.sites
	// The first scan is done with the project once it has seen this.
	r.eng.setState("sb-"+siteA+"-mailer", "restarting")
	log := logged(func() {
		again.runUntil(t, func() bool { return r.sites.get(siteA).Observed.Services[0].State == "restarting" })
	})
	again.wantRunning(t, "after the restart")
	if !maps.Equal(was, r.eng.containerIDs()) {
		t.Errorf("containers were %v, are %v", was, r.eng.containerIDs())
	}
	if w := warnings(log, siteA); len(w) != 1 || !strings.Contains(w[0], "services.mailer") || !strings.Contains(w[0], "owner=acct") {
		t.Errorf("the operator is told: %q", w)
	}
	if w := warnings(log, siteB); len(w) != 0 {
		t.Errorf("an ordinary project: %q", w)
	}
}

func TestUnmountedDataPathIsATmpfs(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", "services:\n  db:\n    image: mysql-8.4\n")
	r.reconcile(t, siteA, true)
	db := r.eng.containers["sb-"+siteA+"-db"]
	if db == nil || db.body.HostConfig.Tmpfs["/var/lib/mysql"] == "" {
		t.Fatalf("unmounted data path: %+v", db)
	}
	if _, ok := r.eng.networks[egressName(siteA)]; ok {
		t.Error("an egress network exists with no service needing it")
	}
	if db.body.WorkingDir != "/tmp" {
		t.Errorf("workdir without volumes = %q", db.body.WorkingDir)
	}
}

// What the Engine would have to make in a volume to mount something there, or
// to start in, is made beforehand: the Engine makes it as root.
func TestMountPointsInsideAVolumeAreMadeFirst(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", `services:
  app:
    image: alpine-node-22
    working_dir: /srv/api/src
    volumes: ['data:/srv/var/data', 'app:/srv', 'cache:/srv/var/data/x/cache:ro', 'other:/srvice']
`)
	r.sites.mountPointErr = func(p string) error { return errors.New("a link leads out of it: " + p) }
	log := logged(func() { r.reconcile(t, siteA, true) })
	if w := warnings(log, siteA); len(w) == 0 || strings.Contains(log, "api") || strings.Contains(log, "cache") {
		t.Errorf("the log must say that a mount point could not be made, and name no folder of the project's:\n%s", log)
	}
	if r.eng.containers["sb-"+siteA+"-app"] == nil {
		t.Fatal("a mount point that could not be made kept the project from starting")
	}
	slices.Sort(r.sites.mountPoints)
	if got, want := strings.Join(r.sites.mountPoints, "; "), "app api/src; app var/data; data x/cache"; got != want {
		t.Errorf("made %q, want %q", got, want)
	}
}

// A scratch mount inside a volume needs its folder there too, and what lies in
// a scratch mount needs none.
func TestMountPointsOfScratchMounts(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", "services:\n  app:\n    image: alpine-node-22\n    working_dir: /tmp/x\n    volumes: ['app:/srv', 'in:/tmp/in']\n  db:\n    image: mysql-8.4\n    volumes: ['lib:/var/lib/mysql', 'run:/var/run']\n")
	r.reconcile(t, siteA, true)
	if got, want := strings.Join(r.sites.mountPoints, "; "), "run mysqld"; got != want {
		t.Errorf("made %q, want %q", got, want)
	}
}

// A folder mounted above the data path leaves that path to Docker, which would
// keep it in a volume of its own that no storage cap sees. Such a project does
// not start, whether or not it ran before, and no container is ever created
// without something at the path itself.
func TestAFolderAboveTheDataPathDoesNotCoverIt(t *testing.T) {
	r := newRig(t)
	const file = "services:\n  db:\n    image: mysql-8.4\n    volumes: [\"x:/var/lib\"]\n"
	for _, ran := range []bool{false, true} {
		cs := r.sites.add(siteA, "acct", file)
		if ran {
			cs.Observed.RanHash = fileHash(*cs)
		}
		r.reconcile(t, siteA, true)
		st := r.sites.get(siteA).Observed
		if st.Status != store.ContainerError || !strings.Contains(st.Message, "(e.g. x-data:/var/lib/mysql)") || r.eng.created != 0 {
			t.Errorf("ran before %v: %+v, %d containers", ran, st, r.eng.created)
		}
	}
	img, _ := Lookup("mysql-8.4")
	for target, want := range map[string]bool{"/var/lib": true, "/var/lib/mysql": false} {
		body, err := r.m.createBody(context.Background(), siteA, Service{Name: "db", Image: img, Volumes: []Volume{{Folder: "x", Target: target}}}, r.m.mount, ext.ContainerLimits{MemoryMB: 512, CPUs: 1, Pids: 10}, "net")
		if err != nil {
			t.Fatal(err)
		}
		if _, got := body.HostConfig.Tmpfs["/var/lib/mysql"]; got != want {
			t.Errorf("x:%s: a tmpfs at the data path: %v, want %v", target, got, want)
		}
	}
}

func TestNamedVolumeUsesSubpath(t *testing.T) {
	r := newRig(t)
	r.eng.mounts[0].Type, r.eng.mounts[0].Name = "volume", "sitebin_data"
	if !r.m.setup(context.Background()) {
		t.Fatal(r.m.setupErr)
	}
	r.sites.add(siteA, "acct", "services:\n  app:\n    image: alpine-node-22\n    volumes: ['app:/srv:ro']\n")
	r.reconcile(t, siteA, true)
	mt := r.eng.containers["sb-"+siteA+"-app"].body.HostConfig.Mounts[0]
	if mt.Type != "volume" || mt.Source != "sitebin_data" || mt.VolumeOptions == nil || mt.VolumeOptions.Subpath != "sites/"+siteA+"/files/app" || !mt.ReadOnly {
		t.Errorf("mount = %+v %+v", mt, mt.VolumeOptions)
	}
}

// Sitebin's data folder can itself be one folder of a named volume
// (`--mount type=volume,src=host,dst=/data,volume-subpath=node1`), as on a
// host whose snapshots agent swaps the folder. Docker names only the volume
// under Mounts; the folder is in HostConfig.Mounts. A project's volume is
// then a folder below that one, never the volume's root.
func TestNamedVolumeSubpathOfTheDataFolder(t *testing.T) {
	r := newRig(t)
	r.eng.mounts[0].Type, r.eng.mounts[0].Name, r.eng.mounts[0].Source = "volume", "host", "/var/lib/docker/volumes/host/_data"
	r.eng.hostMounts = []Mount{
		{Type: "volume", Source: "socks", Target: "/run/sitebin-agent"},
		{Type: "volume", Source: "host", Target: "/data/", VolumeOptions: &VolumeOptions{Subpath: "node1"}},
	}
	if !r.m.setup(context.Background()) {
		t.Fatal(r.m.setupErr)
	}
	r.sites.add(siteA, "acct", "services:\n  app:\n    image: alpine-node-22\n    volumes: ['app:/srv']\n")
	r.reconcile(t, siteA, true)
	mt := r.eng.containers["sb-"+siteA+"-app"].body.HostConfig.Mounts[0]
	if mt.Type != "volume" || mt.Source != "host" || mt.VolumeOptions == nil || mt.VolumeOptions.Subpath != "node1/sites/"+siteA+"/files/app" {
		t.Errorf("mount = %+v %+v", mt, mt.VolumeOptions)
	}
}

func TestChangesRestartAndNothingElseDoes(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if r.eng.created != 2 {
		t.Fatalf("created = %d", r.eng.created)
	}
	r.reconcile(t, siteA, false)
	if r.eng.created != 2 {
		t.Errorf("an unchanged project was restarted: %d", r.eng.created)
	}

	r.sites.update(siteA, func(cs *ext.ContainerSite) {
		cs.Compose = []byte(strings.Replace(example, "development", "production", 1))
	})
	r.reconcile(t, siteA, false)
	if r.eng.created != 4 || len(r.eng.containers) != 2 {
		t.Errorf("a changed compose file did not restart: created=%d live=%d", r.eng.created, len(r.eng.containers))
	}
	if !slices.Contains(r.eng.containers["sb-"+siteA+"-app"].body.Env, "NODE_ENV=production") {
		t.Error("the restarted container runs the old environment")
	}

	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, false)
	if r.eng.created != 6 {
		t.Errorf("restart did not restart: %d", r.eng.created)
	}
}

func TestBrokenComposeIsReportedOnce(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)

	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte("services:\n  app:\n    image: nginx\n") })
	r.sites.mu.Lock()
	delete(r.sites.endpoints, siteA)
	r.sites.mu.Unlock()
	r.reconcile(t, siteA, false)
	cs := r.sites.get(siteA)
	if cs.Observed.Status != store.ContainerError || !strings.Contains(cs.Observed.Message, "not one of Sitebin's images") {
		t.Fatalf("state = %+v", cs.Observed)
	}
	if _, ok := r.sites.synced(siteA); ok {
		t.Error("a file that does not parse changed the site's addresses")
	}
	if len(r.eng.containers) != 0 {
		t.Error("the old project kept running under a broken file")
	}
	created := r.eng.created
	r.reconcile(t, siteA, false)
	if r.eng.created != created || r.sites.get(siteA).Observed.Message != cs.Observed.Message {
		t.Error("a broken file was retried")
	}

	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose, cs.ComposeErr = nil, store.ComposeFile+" is missing" })
	r.reconcile(t, siteA, false)
	if msg := r.sites.get(siteA).Observed.Message; !strings.Contains(msg, "missing") {
		t.Errorf("missing file: %q", msg)
	}
}

// Projects of one account that start at the same time are counted one after the
// other: each sees the ones that got a place before it.
func TestPlanCapHoldsForProjectsStartedAtOnce(t *testing.T) {
	r := newRig(t)
	r.caps["acct"], r.caps["other"] = 5, 2
	var ids []string
	for c := 'a'; c <= 'h'; c++ {
		id := strings.Repeat(string(c), 26)
		r.sites.add(id, "acct", example) // 2 services each
		ids = append(ids, id)
	}
	const others = "zzzzzzzzzzzzzzzzzzzzzzzzzz"
	r.sites.add(others, "other", example)
	ids = append(ids, others)
	r.sites.onList = func() { time.Sleep(5 * time.Millisecond) } // all have read the sites before one is recorded
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { r.m.reconcileID(context.Background(), id, true) })
	}
	wg.Wait()
	running := 0
	for _, id := range ids[:8] {
		switch st := r.sites.get(id).Observed; {
		case st.Status == store.ContainerRunning:
			running++
		case !strings.Contains(st.Message, "allows 5 container(s)"):
			t.Errorf("%s: %+v", id, st)
		}
	}
	if running != 2 || r.eng.created != 6 {
		t.Errorf("%d projects of 2 containers run on a plan of 5, and %d containers were created", running, r.eng.created)
	}
	if st := r.sites.get(others).Observed; st.Status != store.ContainerRunning {
		t.Errorf("another account's project: %+v", st)
	}
}

// Of projects that ran before and are started at once, the plan refuses only
// what is too much: each has its services on record as starting, and one that is
// refused no longer takes a place.
func TestTheRoomLeftGoesToOneOfTheProjectsStartedAtOnce(t *testing.T) {
	r := newRig(t)
	ids := []string{siteA, siteB, strings.Repeat("c", 26), strings.Repeat("d", 26)}
	r.caps["acct"] = 2 * len(ids)
	for _, id := range ids {
		r.sites.add(id, "acct", example)
		r.reconcile(t, id, true)
		r.sites.update(id, press)
	}
	r.caps["acct"] = 5
	r.eng.stopHook = func(context.Context, string) { time.Sleep(20 * time.Millisecond) } // an app takes a while to end
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { r.m.reconcileID(context.Background(), id, true) })
	}
	wg.Wait()
	running := 0
	for _, id := range ids {
		switch st := r.sites.get(id).Observed; {
		case st.Status == store.ContainerRunning:
			running++
		case !strings.Contains(st.Message, "allows 5 container(s)") || len(r.ids(id)) != 0:
			t.Errorf("%s: %+v, containers %v", id, st, r.ids(id))
		}
	}
	if running != 2 {
		t.Errorf("%d projects of 2 containers run on a plan of 5, want 2", running)
	}
}

// A project that was refused has no containers: the full scan removes what an
// ending of Sitebin, or Docker, left of it.
func TestARefusedProjectKeepsNoContainers(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.update(siteA, press)
	r.caps["acct"] = 1
	for name := range r.ids(siteA) {
		r.eng.removeErr[containerName(siteA, name)] = errors.New("docker is busy")
	}
	r.reconcile(t, siteA, true)
	st := r.sites.get(siteA).Observed
	if st.Status != store.ContainerError || len(r.ids(siteA)) == 0 {
		t.Fatalf("%+v, containers %v; want a refused project with containers left", st, r.ids(siteA))
	}
	clear(r.eng.removeErr)
	r.m.fullScan(context.Background())
	if now := r.sites.get(siteA).Observed; len(r.ids(siteA)) != 0 || now.Message != st.Message {
		t.Errorf("%+v, containers %v", now, r.ids(siteA))
	}
}

// A scan that waits for an app to end holds up nobody else's project.
func TestTheLoopGoesOnDuringAFullScan(t *testing.T) {
	oldTick, oldScan := tickEvery, scanEvery
	tickEvery, scanEvery = 5*time.Millisecond, 20*time.Millisecond
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.sites.add(siteB, "other", example)
	r.sites.update(siteB, func(cs *ext.ContainerSite) { cs.Enabled = false })
	const first = "cccccccccccccccccccccccccc"
	r.sites.add(first, "other", example)
	r.sites.update(first, func(cs *ext.ContainerSite) { cs.Enabled = false })
	r.caps["other"] = 4
	r.reconcile(t, siteA, true)
	stopping, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	r.eng.removeHook = func(_ context.Context, name string) error {
		if strings.Contains(name, siteA) {
			once.Do(func() { close(stopping) })
			<-release
		}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); r.m.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
		tickEvery, scanEvery = oldTick, oldScan
	})
	start := func(id string) bool {
		r.sites.update(id, func(cs *ext.ContainerSite) { cs.Enabled = true; cs.RestartSeq++ })
		r.m.Kick(id)
		for range 500 {
			if r.sites.get(id).Observed.Status == store.ContainerRunning {
				return true
			}
			time.Sleep(5 * time.Millisecond)
		}
		return false
	}
	if !start(first) {
		t.Fatal("the loop does not run")
	}
	r.mu.Lock()
	r.caps["acct"] = 0 // the next scan stops siteA
	r.mu.Unlock()
	select {
	case <-stopping:
	case <-time.After(10 * time.Second):
		close(release)
		t.Fatal("the scan did not stop the project over its plan")
	}
	started := start(siteB)
	close(release)
	if !started {
		t.Error("a project was not started while a scan waited for another one's app to end")
	}
}

// A start that fails says nothing about what the project has run so far. What it
// had recorded stays, down to the folder of its database: another node may know
// from nowhere else that there is one.
func TestAFailedStartKeepsTheServicesThatRan(t *testing.T) {
	for what, fail := range map[string]func(r *rig){
		"an unknown plan": func(r *rig) { r.capErr = errors.New("paygate down") },
		"no compose file": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose, cs.ComposeErr = nil, store.ComposeFile+" is missing" })
		},
		"a broken one": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte("services: [") })
		},
		"the engine": func(r *rig) { r.eng.createErr = errors.New("no space left on device") },
	} {
		t.Run(what, func(t *testing.T) {
			r := newRig(t)
			r.sites.add(siteA, "acct", example)
			r.reconcile(t, siteA, true)
			ran := r.sites.get(siteA).Observed
			fail(r)
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			for range 2 {
				r.reconcile(t, siteA, true)
				got := r.sites.get(siteA).Observed
				if got.Status != store.ContainerError || got.Message == "" || !got.AppliedAt.Equal(ran.AppliedAt) {
					t.Fatalf("state = %+v", got)
				}
				if len(got.Services) != len(ran.Services) {
					t.Fatalf("services = %+v, want the %d that ran", got.Services, len(ran.Services))
				}
				for i, s := range got.Services {
					want := ran.Services[i]
					want.State = ""
					if !reflect.DeepEqual(s, want) {
						t.Errorf("service %+v, want %+v", s, want)
					}
				}
			}
		})
	}
}

// A database that ran before the start failed has its files in the project's
// folder, so it is recorded, also the first time. One that never ran is not.
func TestAFailedStartRecordsWhatRan(t *testing.T) {
	const cache = "\n  zcache:\n    image: alpine-node-22\n    volumes: ['zcache:/data']\n"
	r := newRig(t)
	r.caps["acct"] = 5
	r.sites.add(siteA, "acct", "services:\n  app:\n    image: alpine-node-22\n    volumes: ['app:/app']\n")
	r.reconcile(t, siteA, true)
	before := r.sites.get(siteA).Observed
	names := func() (out []string) {
		for _, s := range r.sites.get(siteA).Observed.Services {
			out = append(out, s.Name+"="+strings.Join(s.Volumes, ","))
		}
		return out
	}

	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = []byte(example + cache) })
	for _, step := range []struct {
		fails string
		want  []string
	}{
		{"app", []string{"app=app:/app"}},
		{"db", []string{"app=sitebin-rootfolder-1:/usr/src/app"}},
		{"zcache", []string{"app=sitebin-rootfolder-1:/usr/src/app", "db=sitebin-rootfolder-2:/var/lib/mysql"}},
	} {
		r.eng.createErrs = map[string]error{containerName(siteA, step.fails): errors.New("no space left on device")}
		r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
		r.reconcile(t, siteA, true)
		got := r.sites.get(siteA).Observed
		if got.Status != store.ContainerError || !got.AppliedAt.Equal(before.AppliedAt) || !slices.Equal(names(), step.want) {
			t.Errorf("%s fails: %s, started at %s, with %v; want %v", step.fails, got.Status, got.AppliedAt, names(), step.want)
		}
	}
}

func TestPlanCapCountsEveryProject(t *testing.T) {
	r := newRig(t)
	r.caps["acct"] = 3
	r.sites.add(siteA, "acct", example) // 2 services
	r.reconcile(t, siteA, true)
	if r.sites.get(siteA).Observed.Status != store.ContainerRunning {
		t.Fatal("first project did not start")
	}
	r.sites.add(siteB, "acct", example) // 2 more: 4 > 3
	r.reconcile(t, siteB, true)
	cs := r.sites.get(siteB)
	if cs.Observed.Status != store.ContainerError || !strings.Contains(cs.Observed.Message, "allows 3 container(s)") ||
		!strings.Contains(cs.Observed.Message, "needs 2") || !strings.Contains(cs.Observed.Message, "use 2") {
		t.Fatalf("over the cap: %+v", cs.Observed)
	}
	if _, ok := r.eng.containers["sb-"+siteB+"-app"]; ok {
		t.Error("a project over the cap was started")
	}
	if got, _ := r.sites.synced(siteB); len(got) != 2 {
		t.Errorf("a project the plan refuses still shows its addresses: synced %v", got)
	}

	r.caps["acct"] = 0
	r.sites.update(siteB, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteB, true)
	if msg := r.sites.get(siteB).Observed.Message; msg != "your plan does not include containers" {
		t.Errorf("no containers on the plan: %q", msg)
	}
}

func TestServicesOfCountsAcrossProjects(t *testing.T) {
	r := newRig(t)
	const siteC = "cccccccccccccccccccccccccc"
	r.caps["acct"], r.caps["other"] = 10, 10
	r.sites.add(siteA, "acct", example) // 2 services
	r.reconcile(t, siteA, true)
	r.sites.add(siteB, "acct", example) // 2 more
	r.reconcile(t, siteB, true)
	r.sites.add(siteC, "other", example)
	r.reconcile(t, siteC, true)
	if got := r.m.ServicesOf("acct"); got != 4 {
		t.Errorf("ServicesOf(acct) = %d, want 4 across two projects", got)
	}
	if got := r.m.ServicesOf("other"); got != 2 {
		t.Errorf("ServicesOf(other) = %d, want 2", got)
	}
	if n, err := r.m.ServicesOfErr("acct"); err != nil || n != 4 {
		t.Errorf("ServicesOfErr(acct) = %d, %v", n, err)
	}
	if got := r.m.ServicesOf("nobody"); got != 0 {
		t.Errorf("ServicesOf(nobody) = %d, want 0", got)
	}
}

func TestUnknownPlanStartsNothingAndRetries(t *testing.T) {
	r := newRig(t)
	r.capErr = errors.New("paygate down")
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	cs := r.sites.get(siteA)
	if len(r.eng.containers) != 0 || cs.Observed.Status != store.ContainerError || cs.Observed.AppliedHash != "" {
		t.Fatalf("unknown plan: %+v, %d containers", cs.Observed, len(r.eng.containers))
	}
	if r.m.retryAt[siteA].IsZero() {
		t.Error("no retry scheduled")
	}
	r.capErr = nil
	r.reconcile(t, siteA, false) // still backing off
	if len(r.eng.containers) != 0 {
		t.Error("the back-off was ignored")
	}
	r.m.now = func() time.Time { return time.Now().Add(2 * retryAfter) }
	r.reconcile(t, siteA, false)
	if r.sites.get(siteA).Observed.Status != store.ContainerRunning {
		t.Errorf("not started after the back-off: %+v", r.sites.get(siteA).Observed)
	}
}

func TestDeployFailureIsRetriedAndCleanedUp(t *testing.T) {
	r := newRig(t)
	r.eng.createErr = errors.New("no space left on device")
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	cs := r.sites.get(siteA)
	if cs.Observed.Status != store.ContainerError || !strings.Contains(cs.Observed.Message, "no space left") || cs.Observed.AppliedHash != "" {
		t.Fatalf("state = %+v", cs.Observed)
	}
	if len(r.eng.networks) != 0 {
		t.Errorf("a failed deploy left networks: %v", r.eng.networks)
	}
}

func TestStopAndDisable(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
	if err := r.m.Stop(siteA); err != nil {
		t.Fatal(err)
	}
	if len(r.eng.containers) != 0 || len(r.eng.networks) != 0 {
		t.Errorf("after Stop: %d containers, networks %v", len(r.eng.containers), r.eng.networks)
	}
	if cs := r.sites.get(siteA); cs.Observed.Status != store.ContainerStopped {
		t.Errorf("state = %+v", cs.Observed)
	}
	r.reconcile(t, siteA, false)
	if r.eng.created != 2 {
		t.Error("a disabled project was started again")
	}
	if r.m.known[siteA] {
		t.Error("a stopped site stays on the tick")
	}

	// Expired: stopped even though enabled.
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled, cs.Expired = true, true })
	r.reconcile(t, siteA, true)
	if cs := r.sites.get(siteA); cs.Observed.Status != store.ContainerStopped || cs.Observed.Message != "the site has expired" || len(r.eng.containers) != 0 {
		t.Errorf("expired: %+v", cs.Observed)
	}
}

// A locked project is stopped like an expired one, even though its owner left
// it enabled, and it starts again only when its restart sequence moves —
// which is what an unlock does.
func TestLockedProjectStops(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	if len(r.eng.containers) == 0 {
		t.Fatal("the project did not start")
	}
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Locked = true })
	r.reconcile(t, siteA, false)
	cs := r.sites.get(siteA)
	if cs.Observed.Status != store.ContainerStopped || cs.Observed.Message != "the site is locked by the operator" {
		t.Errorf("locked: %+v", cs.Observed)
	}
	if len(r.eng.containers) != 0 || len(r.eng.networks) != 0 {
		t.Errorf("a locked project kept %d containers, networks %v", len(r.eng.containers), r.eng.networks)
	}
	if r.m.known[siteA] {
		t.Error("a locked site stays on the tick")
	}
	if counts(r.sites.get(siteA)) {
		t.Error("a locked project counts against its owner's cap")
	}

	// Unlocked: the core bumped the sequence, and the project comes back.
	created := r.eng.created
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Locked = false; cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	if r.eng.created == created || r.sites.get(siteA).Observed.Status != store.ContainerRunning {
		t.Errorf("unlocked project not restarted: %+v", r.sites.get(siteA).Observed)
	}
}

// The full scan treats a locked site as unwanted, so whatever is left of it
// goes even when the runtime was not told about the lock (the CLI's).
func TestFullScanRemovesALockedProject(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Locked = true })
	r.m.fullScan(context.Background())
	if _, ok := r.eng.containers["sb-"+siteA+"-app"]; ok {
		t.Error("the scan kept a locked project's container")
	}
}

func TestFullScanRemovesOrphans(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	// A site that was deleted without anyone telling the runtime.
	r.eng.containers["sb-zzz-app"] = &fakeContainer{id: "orphan", name: "sb-zzz-app", state: "running",
		body: CreateBody{Labels: map[string]string{labelManaged: "true", labelSite: "zzz", labelService: "app"}}}
	r.eng.networks["sb-zzz"] = map[string]string{labelManaged: "true", labelSite: "zzz"}
	// Something that is not Sitebin's at all.
	r.eng.containers["postgres"] = &fakeContainer{id: "p", name: "postgres", state: "running", body: CreateBody{Labels: map[string]string{}}}

	r.m.fullScan(context.Background())
	if _, ok := r.eng.containers["sb-zzz-app"]; ok {
		t.Error("orphan container survived")
	}
	if _, ok := r.eng.networks["sb-zzz"]; ok {
		t.Error("orphan network survived")
	}
	if _, ok := r.eng.containers["postgres"]; !ok {
		t.Error("the scan removed a container that is not Sitebin's")
	}
	if _, ok := r.eng.containers["sb-"+siteA+"-app"]; !ok {
		t.Error("the scan removed a wanted container")
	}
}

func TestFullScanRefreshesAndHeals(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)

	// A redeploy of Sitebin: the new container is on no project network.
	r.eng.attached[networkName(siteA)] = nil
	r.eng.containers["sb-"+siteA+"-db"].state = "restarting"
	r.m.fullScan(context.Background())
	if !slices.Contains(r.eng.attached[networkName(siteA)], "self-sitebin") {
		t.Error("Sitebin was not re-attached")
	}
	if st := r.sites.get(siteA).Observed.Services[1].State; st != "restarting" {
		t.Errorf("db state = %q", st)
	}

	// A container that vanished brings the project back.
	delete(r.eng.containers, "sb-"+siteA+"-app")
	r.m.fullScan(context.Background())
	if _, ok := r.eng.containers["sb-"+siteA+"-app"]; !ok {
		t.Error("a vanished container was not recreated")
	}
}

func TestDowngradeStopsNewestFirst(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.m.now = func() time.Time { return time.Now().Add(time.Hour) }
	r.sites.add(siteB, "acct", "services:\n  web:\n    image: alpine-node-22\n")
	r.reconcile(t, siteB, true)

	r.caps["acct"] = 2 // A (2) + B (1) = 3 > 2: B is newer and goes
	r.m.enforcePlans(context.Background())
	if st := r.sites.get(siteB).Observed; st.Status != store.ContainerStopped || !strings.Contains(st.Message, "allows 2") {
		t.Errorf("B = %+v", st)
	}
	if r.sites.get(siteA).Observed.Status != store.ContainerRunning {
		t.Error("the older project was stopped")
	}
	// Held off: the next tick does not start it again.
	r.reconcile(t, siteB, false)
	if _, ok := r.eng.containers["sb-"+siteB+"-web"]; ok {
		t.Error("a held-off project was restarted by the tick")
	}

	r.capErr = errors.New("down")
	r.caps["acct"] = 0
	r.m.enforcePlans(context.Background())
	if r.sites.get(siteA).Observed.Status != store.ContainerRunning {
		t.Error("an unknown plan stopped a project")
	}
}

func TestStorageCapStopsTheProject(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.bytes[siteA] = 2 << 30
	r.m.enforceStorage(context.Background())
	st := r.sites.get(siteA).Observed
	if st.Status != store.ContainerStopped || !strings.Contains(st.Message, "storage") || len(r.eng.containers) != 0 {
		t.Errorf("over storage: %+v, %d containers", st, len(r.eng.containers))
	}
}

// The account cap stops a project too: its files plus the account's other
// sites past the cap. Its own repository still never counts.
func TestEnforceStorageCountsTheAccount(t *testing.T) {
	r := newRig(t)
	cs := r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.mu.Lock()
	cs.AccountCap, cs.AccountOthers = 1000, 600
	r.sites.mu.Unlock()
	r.sites.bytes[siteA] = 400 // exactly at the cap: runs
	r.sites.gitBytes[siteA] = 10 << 20
	r.m.enforceStorage(context.Background())
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Fatalf("at the account cap: %+v", st)
	}
	r.sites.bytes[siteA] = 401
	r.m.enforceStorage(context.Background())
	st := r.sites.get(siteA).Observed
	if st.Status != store.ContainerStopped || !strings.Contains(st.Message, "your sites use 1001 B of the 1000 B") || len(r.eng.containers) != 0 {
		t.Errorf("over the account cap: %+v, %d containers", st, len(r.eng.containers))
	}
}

// An owner whose plan has ended keeps that plan's storage while its grace
// runs, so the smaller caps the sites already carry stop nothing.
func TestEnforceStorageLeavesAnEndedPlanItsOwn(t *testing.T) {
	r := newRig(t)
	cs := r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.mu.Lock()
	cs.MaxBytes, cs.AccountCap, cs.AccountOthers = 100, 100, 50
	r.sites.mu.Unlock()
	r.sites.bytes[siteA] = 900
	siteCap, accountCap, ok := int64(1000), int64(1000), true
	r.m.KeepStorage(func(owner string) (int64, int64, bool) { return siteCap, accountCap, ok && owner == "acct" })
	for _, caps := range [][2]int64{{1000, 1000}, {0, 1000}, {1000, 0}} {
		siteCap, accountCap = caps[0], caps[1]
		r.m.enforceStorage(context.Background())
		if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
			t.Fatalf("kept caps %v: %+v", caps, st)
		}
	}
	// A start asks for the storage too, and goes by the same caps.
	siteCap, accountCap = 1000, 1000
	restart := func() { r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ }) }
	created := r.eng.created
	restart()
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || r.eng.created == created {
		t.Fatalf("a restart in the grace: %+v, %d containers created", st, r.eng.created-created)
	}
	siteCap, accountCap = 1000, 949
	r.m.enforceStorage(context.Background())
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped || !strings.Contains(st.Message, "950 B of the 949 B") {
		t.Errorf("over the ended plan's cap: %+v", st)
	}
	restart()
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; runs(st) || !strings.Contains(st.Message, "950 B of the 949 B") {
		t.Errorf("a restart over the ended plan's cap: %+v", st)
	}
	accountCap = 1000
	restart()
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Fatalf("a restart with room again: %+v", st)
	}
	ok = false
	r.m.enforceStorage(context.Background())
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped {
		t.Errorf("after the grace: %+v", st)
	}
}

// What a measurement would stop is not started either: neither by its owner,
// nor by a changed file, nor because its containers are gone. Its files are
// measured again at each start, so freeing space is all it takes.
func TestAProjectOverItsStorageIsNotStarted(t *testing.T) {
	over := map[string]struct {
		set  func(r *rig)
		says string
	}{
		"its own": {func(r *rig) { r.sites.bytes[siteA] = 2 << 30 }, "the project uses 2.0 GB of its 1.0 GB storage"},
		"the account's": {func(r *rig) {
			r.sites.bytes[siteA] = 401
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.AccountCap, cs.AccountOthers = 1000, 600 })
		}, "your sites use 1001 B of the 1000 B storage"},
		"empty files": {func(r *rig) { r.sites.entries[siteA] = 500_001 }, "the project holds 500001 files and folders, of the 500000 its storage has room for"},
	}
	ways := map[string]func(r *rig){
		"start": func(r *rig) {
			r.m.enforceStorage(context.Background())
			if st := r.sites.get(siteA).Observed; st.Status != store.ContainerStopped {
				t.Fatalf("over its storage: %+v", st)
			}
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			r.reconcile(t, siteA, true)
		},
		"restart": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			r.reconcile(t, siteA, true)
		},
		"a changed file": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Compose = append(cs.Compose, "\n# more\n"...) })
			r.reconcile(t, siteA, false)
		},
		"its containers gone": func(r *rig) {
			r.eng.mu.Lock()
			clear(r.eng.containers)
			r.eng.mu.Unlock()
			r.m.lastQuota = r.m.now() // the scan itself does not measure
			r.m.fullScan(context.Background())
		},
	}
	for name, o := range over {
		for way, do := range ways {
			t.Run(name+"/"+way, func(t *testing.T) {
				r := newRig(t)
				r.sites.add(siteA, "acct", example)
				r.reconcile(t, siteA, true)
				o.set(r)
				created := r.eng.created
				do(r)
				st := r.sites.get(siteA).Observed
				if r.eng.created != created || len(r.eng.containers) != 0 || runs(st) {
					t.Fatalf("%d containers were created, %d are left: %+v", r.eng.created-created, len(r.eng.containers), st)
				}
				if !strings.Contains(st.Message, o.says) || !strings.Contains(st.Message, "press Start") {
					t.Errorf("the owner is told %q", st.Message)
				}
				// It is no error that is tried again.
				later := time.Now().Add(time.Hour)
				r.m.now = func() time.Time { return later }
				r.reconcile(t, siteA, false)
				if r.eng.created != created {
					t.Error("started again by itself")
				}
				// With space again, Start starts it.
				r.sites.bytes[siteA], r.sites.entries[siteA] = 1, 1
				r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
				r.reconcile(t, siteA, true)
				if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
					t.Errorf("with space again: %+v", st)
				}
			})
		}
	}
}

// Files and folders take a place on the disk whatever is in them. How many a
// project may hold grows with its storage, from what no ordinary project needs.
func TestHowManyFilesAProjectMayHold(t *testing.T) {
	const mb, gb = 1 << 20, 1 << 30
	for _, c := range []struct {
		site, account int64
		want          int
	}{
		{100 * mb, 0, 500_000},
		{1 * gb, 0, 500_000},
		{100 * gb, 0, 6_553_600},
		{0, 100 * gb, 6_553_600},
		{100 * gb, 10 * gb, 655_360}, // the smaller of the two
		{10 * gb, 100 * gb, 655_360},
	} {
		cs := ext.ContainerSite{MaxBytes: c.site, AccountCap: c.account}
		if over := overStorage(cs, ext.SiteInfo{Entries: c.want}); over != "" {
			t.Errorf("%+v: %q", c, over)
		}
		if over := overStorage(cs, ext.SiteInfo{Entries: c.want + 1}); over == "" {
			t.Errorf("%+v: one more is allowed", c)
		}
	}
}

// A project whose storage cannot be counted may start: its app is who can open
// the folder again. And one nobody can look at right now is tried again later.
func TestAStartWithoutAMeasurement(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.sites.uncounted[siteA] = "this folder cannot be read: app/secret"
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Errorf("a folder nobody can read: %+v", st)
	}

	r = newRig(t)
	r.sites.add(siteA, "acct", example)
	r.sites.infoGone = true
	r.reconcile(t, siteA, true)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerError || r.eng.created != 0 {
		t.Errorf("no answer: %+v", st)
	}
	r.sites.infoGone = false
	later := time.Now().Add(2 * retryAfter)
	r.m.now = func() time.Time { return later }
	r.reconcile(t, siteA, false)
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning {
		t.Errorf("an answer again: %+v", st)
	}
}

// The one deliberate exception to "files and repository share one cap": a
// push must never stop a running app, so the stop rule counts files only.
func TestEnforceStorageIgnoresRepository(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	// MaxBytes is the rig's cap: files alone under it, files + repository over.
	cap := r.sites.get(siteA).MaxBytes
	if cap <= 0 {
		t.Fatalf("the rig site has no byte cap (%d)", cap)
	}
	r.sites.bytes[siteA] = cap - 1
	r.sites.gitBytes[siteA] = 10 << 20
	r.m.enforceStorage(context.Background())
	if st := r.sites.get(siteA).Observed; st.Status != store.ContainerRunning || len(r.eng.containers) == 0 {
		t.Errorf("a repository stopped a project under its cap by files: %+v, %d containers", st, len(r.eng.containers))
	}
}

// A project whose storage cannot be counted twice in a row is stopped: a
// folder nobody can read would otherwise hide any number of bytes from the
// cap. Once is not enough, since an app may be at work on its permissions.
func TestEnforceStorageStopsAProjectNobodyCanMeasure(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	const why = "this folder cannot be read: app/secret"
	measure := func(what, reason, wantStatus string) ext.ContainerState {
		t.Helper()
		r.sites.uncounted[siteA] = reason
		r.m.enforceStorage(context.Background())
		st := r.sites.get(siteA).Observed
		if st.Status != wantStatus {
			t.Fatalf("%s: %+v, want %s", what, st, wantStatus)
		}
		return st
	}
	measure("the first time", why, store.ContainerRunning)
	measure("readable again", "", store.ContainerRunning)
	measure("the first time again", why, store.ContainerRunning)
	st := measure("twice in a row", why, store.ContainerStopped)
	if !strings.Contains(st.Message, "app/secret") || len(r.eng.containers) != 0 {
		t.Errorf("stopped with %q, %d containers", st.Message, len(r.eng.containers))
	}

	// Started again, it gets its two measurements again.
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
	r.reconcile(t, siteA, true)
	measure("after a start", why, store.ContainerRunning)

	// Without a cap there is nothing to enforce.
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.MaxBytes = 0 })
	measure("no cap", why, store.ContainerRunning)
	measure("no cap, again", why, store.ContainerRunning)
}

// A scan's list of sites is old by the time it reaches one. A project its
// owner stopped meanwhile must not come back because its containers are gone:
// the site may be serving its files by now.
func TestFullScanStartsNothingThatWasStoppedMeanwhile(t *testing.T) {
	for _, leaves := range []bool{false, true} {
		r := newRig(t)
		r.sites.add(siteA, "acct", example)
		r.reconcile(t, siteA, true)
		created := r.eng.created
		r.eng.listHook = func() {
			r.eng.mu.Lock()
			r.eng.listHook = nil
			r.eng.mu.Unlock()
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled, cs.Container = false, !leaves })
			if err := r.m.Stop(siteA); err != nil {
				t.Error(err)
			}
		}
		r.m.fullScan(context.Background())
		if r.eng.created != created || len(r.eng.containers) != 0 {
			t.Errorf("left container mode %v: the scan started it again (%d containers)", leaves, len(r.eng.containers))
		}
		if st := r.sites.get(siteA).Observed.Status; st != store.ContainerStopped {
			t.Errorf("left container mode %v: status %s", leaves, st)
		}
	}
}

// Nor does it remove a project that was started since it read the sites.
func TestFullScanLeavesAProjectStartedMeanwhile(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
	r.eng.listHook = func() {
		r.eng.mu.Lock()
		r.eng.listHook = nil
		r.eng.mu.Unlock()
		r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = true; cs.RestartSeq++ })
		r.reconcile(t, siteA, true)
	}
	r.m.fullScan(context.Background())
	if len(r.eng.containers) != 2 || r.eng.created != 2 {
		t.Errorf("%d containers are left of 2, %d were created", len(r.eng.containers), r.eng.created)
	}

	// What it cannot ask about stays until it can.
	r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
	r.sites.getErr = errors.New("disk trouble")
	r.m.fullScan(context.Background())
	if len(r.eng.containers) != 2 {
		t.Errorf("a site that could not be read lost its containers: %d are left", len(r.eng.containers))
	}
	r.sites.getErr = nil
	r.m.fullScan(context.Background())
	if len(r.eng.containers) != 0 {
		t.Errorf("a stopped project keeps %d containers", len(r.eng.containers))
	}
}

// A project the plan or its storage stops is the one that was looked at: one
// its owner stopped or started since keeps its own state.
func TestHoldOffLeavesAProjectThatMovedOn(t *testing.T) {
	for name, move := range map[string]func(r *rig){
		"stopped": func(r *rig) {
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.Enabled = false })
			if err := r.m.Stop(siteA); err != nil {
				t.Error(err)
			}
		},
		"started anew": func(r *rig) {
			r.sites.mu.Lock()
			r.sites.bytes[siteA] = 1
			r.sites.mu.Unlock()
			r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++ })
			r.reconcile(t, siteA, true)
		},
	} {
		r := newRig(t)
		r.sites.add(siteA, "acct", example)
		r.reconcile(t, siteA, true)
		r.sites.bytes[siteA] = 2 << 30
		var want ext.ContainerSite
		left := 0
		r.sites.onList = func() {
			r.sites.mu.Lock()
			r.sites.onList = nil
			r.sites.mu.Unlock()
			r.sites.onInfo = func(string) {
				r.sites.mu.Lock()
				r.sites.onInfo = nil
				r.sites.mu.Unlock()
				defer func() { r.sites.mu.Lock(); r.sites.bytes[siteA] = 2 << 30; r.sites.mu.Unlock() }()
				move(r)
				want, left = r.sites.get(siteA), len(r.eng.containers)
			}
		}
		r.m.enforceStorage(context.Background())
		if got := r.sites.get(siteA); !reflect.DeepEqual(got, want) || len(r.eng.containers) != left {
			t.Errorf("%s: %+v with %d containers, want %+v with %d", name, got.Observed, len(r.eng.containers), want.Observed, left)
		}
	}
}

// The same for a project started since: the scan's empty list of its
// containers is older than they are.
func TestFullScanLeavesAProjectRestartedMeanwhile(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	r.sites.onGet = func(string) {
		r.sites.mu.Lock()
		r.sites.onGet = nil
		r.sites.mu.Unlock()
		r.sites.update(siteA, func(cs *ext.ContainerSite) { cs.RestartSeq++; cs.Observed.AppliedSeq++ })
	}
	created := r.eng.created
	r.eng.listHook = func() {
		r.eng.mu.Lock()
		defer r.eng.mu.Unlock()
		r.eng.listHook = nil
		r.eng.containers = map[string]*fakeContainer{}
	}
	r.m.fullScan(context.Background())
	if r.eng.created != created {
		t.Error("the scan started the project again on a list older than it")
	}
}

func TestGoneSiteIsTornDown(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	delete(r.sites.sites, siteA)
	r.reconcile(t, siteA, false)
	if len(r.eng.containers) != 0 || len(r.eng.networks) != 0 {
		t.Error("a deleted site kept its containers")
	}
}

func TestAllowed(t *testing.T) {
	r := newRig(t)
	if err := r.m.Allowed("acct"); err != nil {
		t.Errorf("paid owner: %v", err)
	}
	if err := r.m.Allowed(""); err == nil {
		t.Error("anonymous allowed")
	}
	if err := r.m.Allowed("free"); err == nil || !strings.Contains(err.Error(), "does not include") {
		t.Errorf("free owner: %v", err)
	}
	r.capErr = errors.New("x")
	if err := r.m.Allowed("acct"); err == nil {
		t.Error("unknown plan allowed")
	}
	r.capErr = nil
	r.eng.pingErr = errors.New("connection refused")
	r.m.setup(context.Background())
	if err := r.m.Allowed("acct"); err == nil || !strings.Contains(err.Error(), "unavailable") {
		t.Errorf("docker down: %v", err)
	}
}

func TestSetupNeedsTheDataMount(t *testing.T) {
	r := newRig(t)
	r.eng.mounts = nil
	if r.m.setup(context.Background()) {
		t.Fatal("setup succeeded without knowing where the data lives")
	}
	r.m.cfg.DataMount = "volume:sitebin_data"
	if !r.m.setup(context.Background()) || r.m.mount != (dataMount{kind: "volume", source: "sitebin_data"}) {
		t.Errorf("override: %v %+v", r.m.setupErr, r.m.mount)
	}
	r.m.cfg.DataMount = "relative/path"
	if r.m.setup(context.Background()) {
		t.Error("a relative data mount was accepted")
	}
}

func TestLogs(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", example)
	r.reconcile(t, siteA, true)
	out, err := r.m.Logs(context.Background(), siteA, "app", 10)
	if err != nil || !strings.Contains(out, "sb-"+siteA+"-app") {
		t.Errorf("logs = %q, %v", out, err)
	}
	if _, err := r.m.Logs(context.Background(), siteA, "nope", 10); err == nil {
		t.Error("logs of an unknown service")
	}
	if _, err := r.m.Logs(context.Background(), siteA, "../etc", 10); err == nil {
		t.Error("a hostile service name reached the engine")
	}
}

func TestDemux(t *testing.T) {
	frame := func(stream byte, s string) []byte {
		h := []byte{stream, 0, 0, 0, 0, 0, 0, byte(len(s))}
		return append(h, s...)
	}
	in := append(frame(1, "out\n"), frame(2, "err\n")...)
	got, err := demux(strings.NewReader(string(in)))
	if err != nil || got != "out\nerr\n" {
		t.Errorf("demux = %q, %v", got, err)
	}
}

// Postgres without a folder keeps its data in memory, like MySQL, and a
// service's own initdb arguments come after the image's, so they win.
func TestPostgresContainer(t *testing.T) {
	r := newRig(t)
	r.sites.add(siteA, "acct", "services:\n  db:\n    image: alpine-postgres-18\n    environment: [\"POSTGRES_INITDB_ARGS=--locale=C\"]\n")
	r.reconcile(t, siteA, true)
	db := r.eng.containers["sb-"+siteA+"-db"]
	if db == nil || db.body.HostConfig.Tmpfs["/var/lib/postgresql"] == "" || db.body.HostConfig.Tmpfs["/var/run/postgresql"] == "" {
		t.Fatalf("container: %+v", db)
	}
	img, own := slices.Index(db.body.Env, "POSTGRES_INITDB_ARGS=--locale-provider=icu --icu-locale=und"), slices.Index(db.body.Env, "POSTGRES_INITDB_ARGS=--locale=C")
	if img < 0 || own < img {
		t.Errorf("env = %q", db.body.Env)
	}
	if !strings.HasPrefix(db.body.Image, "postgres@sha256:") {
		t.Errorf("image = %q", db.body.Image)
	}
}
