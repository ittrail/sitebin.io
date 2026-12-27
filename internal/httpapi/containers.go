package httpapi

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Container sites: the core half. The core records what a container site
// should be doing, routes requests to it, and keeps its files safe; the
// extension's runtime runs it.

// containerRuntime returns the registered runtime, if the instance has one.
// The community build registers no provider, so it never does.
func containerRuntime() (ext.ContainerRuntime, bool) {
	p, ok := ext.Get()
	if !ok {
		return nil, false
	}
	cp, ok := p.(ext.ContainerProvider)
	if !ok {
		return nil, false
	}
	rt := cp.Containers()
	return rt, rt != nil
}

// reclaimTimeout bounds how long a request waits for the runtime to give the
// folders in a site's files that belong to root back. It starts a container
// for that, once whatever else it does with the site is over.
const reclaimTimeout = time.Minute

// silentPause is how long no site's folders are asked for once that timed out:
// the sweep goes from site to site, and each would wait as long.
const silentPause = 5 * time.Minute

// reclaimFolders is the store's reclaimer (store.SetReclaimer). An instance
// that runs no containers has none.
func (a *API) reclaimFolders(viewID, files string) bool {
	if time.Now().UnixNano() < a.engineSilent.Load() {
		return false
	}
	rt, ok := containerRuntime()
	if !ok {
		return false
	}
	rc, ok := rt.(ext.ContainerReclaimer)
	if !ok {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), reclaimTimeout)
	defer cancel()
	err := rc.Reclaim(ctx, viewID, files)
	if err == nil {
		a.reclaimTold.Delete(viewID)
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		a.engineSilent.Store(time.Now().Add(silentPause).UnixNano())
	}
	// The sweep asks again every few minutes; once is enough to say so.
	if was, _ := a.reclaimTold.Swap(viewID, err.Error()); was != err.Error() {
		a.log.Error("folders in a site's files that belong to root could not be taken back", "id", viewID, "err", err)
	}
	return false
}

// errNoContainers is the answer wherever container mode is asked for and the
// instance cannot run it.
var errNoContainers = &apiError{403, "container sites are an Enterprise feature and are not enabled on this instance"}

// containerModeAllowed decides whether site may enter container mode.
func containerModeAllowed(site *store.Site) error {
	rt, ok := containerRuntime()
	if !ok {
		return errNoContainers
	}
	if site.Meta.OwnerAccountID == "" {
		return &apiError{403, "container sites belong to an account: sign in and create the site there"}
	}
	if err := rt.Allowed(site.Meta.OwnerAccountID); err != nil {
		return &apiError{403, err.Error()}
	}
	return nil
}

// enterContainerMode is the side effect of switching a site INTO container
// mode: the project is enabled, and the runtime told to start it. Like every
// write that wants a project running it bumps restart_seq (stoppedProject).
func (a *API) enterContainerMode(site *store.Site) error {
	err := a.st.Update(site, func(m *store.Meta) error {
		if m.Container == nil {
			m.Container = &store.ContainerMeta{}
		}
		m.Container.AppliedAt = nil // leaving did not always clear it
		m.Container.Enabled = true
		m.Container.RestartSeq++
		m.Container.Status = store.ContainerStarting
		m.Container.Message = ""
		return nil
	})
	if err != nil {
		return err
	}
	if rt, ok := containerRuntime(); ok {
		rt.Kick(site.ViewID)
	}
	return nil
}

// notStopped is what a request answers when the runtime did not stop a site's
// project: its reason for one it left running, or else msg.
func (a *API) notStopped(site *store.Site, err error, msg string) *apiError {
	var on *ext.StopRefused
	if errors.As(err, &on) {
		a.log.Info("containers not stopped", "id", site.ViewID, "reason", on.Reason)
		return &apiError{409, on.Reason}
	}
	a.log.Error("stop containers", "id", site.ViewID, "err", err)
	return &apiError{503, msg}
}

// stoppedProject is a container project that a mode change stopped, and how it
// can tell that the project is still stopped. Every write that wants a project
// running bumps restart_seq, so with the same number nobody started it since:
// not even somebody who stopped it again.
type stoppedProject struct {
	a    *API
	site *store.Site
	was  bool // it was wanted before
	seq  int  // restart_seq when it was no longer wanted
}

// still reports whether the project of a site with the settings m has stayed
// stopped. A request that stopped none (nil) knows of no project that has.
func (p *stoppedProject) still(m *store.Meta) bool {
	switch {
	case p == nil:
		return false
	case m.Container == nil:
		return p.seq == 0
	}
	return !m.Container.Enabled && m.Container.RestartSeq == p.seq
}

// errProjectStarted refuses a mode change when the site has a project that the
// request did not stop, or that was started since.
var errProjectStarted = &apiError{409, "the site's containers were started while its mode was being changed, so nothing was changed; try again"}

// leaveContainerMode is the side effect of switching a site OUT of container
// mode, and runs before the mode is written. The site first stops wanting its
// containers, so that the runtime starts none again; then they are removed,
// synchronously; then everything only a container can have made goes from the
// tree: Caddy's file server follows links and would hang on a pipe, and a
// container still running could make another after the purge.
//
// The mode may be written only while the project it answers is still stopped
// (writeSettings asks under the site lock). When a step here fails the site
// stays in container mode, and the project is wanted again; when a later one
// does, that is the caller's to do (wantAgain).
func (a *API) leaveContainerMode(site *store.Site) (_ *stoppedProject, err error) {
	p := &stoppedProject{a: a, site: site}
	if err := a.st.Update(site, func(m *store.Meta) error {
		if m.Container != nil {
			p.was, p.seq = m.Container.Enabled, m.Container.RestartSeq
			m.Container.Enabled = false
		}
		return nil
	}); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			p.wantAgain()
		}
	}()
	if rt, ok := containerRuntime(); ok {
		if err := rt.Stop(site.ViewID); err != nil {
			return nil, a.notStopped(site, err, "the site's containers could not be stopped, so its mode was not changed; try again in a moment")
		}
	}
	if n, err := a.st.PurgeSpecials(site); err != nil {
		return nil, err
	} else if n > 0 {
		a.log.Info("removed links, pipes and sockets left by containers", "id", site.ViewID, "count", n)
	}
	if err := a.st.Update(site, func(m *store.Meta) error {
		if !p.still(m) {
			return errProjectStarted
		}
		if m.Container != nil {
			m.Container.Status = store.ContainerStopped
			// Nobody keeps with what the project ran, so nobody may ask what
			// became of it: in container mode again, it begins anew. Whatever a
			// database of it had is in the site's files, or the site could not
			// have left (refuseHeld).
			m.Container.Services, m.Container.AppliedAt = nil, nil
		}
		return nil
	}); err != nil {
		return nil, err
	}
	return p, nil
}

// wantAgain is the way back from a mode change that failed. Some or all of the
// project has stopped by then, so it starts afresh. One that was started
// meanwhile is wanted, whatever it was before.
func (p *stoppedProject) wantAgain() {
	wanted := false
	if err := p.a.st.Update(p.site, func(m *store.Meta) error {
		wanted = false
		if m.Container == nil || m.Mode != store.ModeContainer {
			return nil
		}
		if p.still(m) {
			m.Container.Enabled = p.was
		}
		if wanted = m.Container.Enabled; wanted {
			m.Container.RestartSeq++
		}
		return nil
	}); err != nil {
		p.a.log.Error("want the containers again after a failed mode change", "id", p.site.ViewID, "err", err)
		return
	}
	if rt, ok := containerRuntime(); ok && wanted {
		rt.Kick(p.site.ViewID)
	}
}

// stopContainersBeforeDelete removes a container site's containers before its
// files go, so nothing keeps writing into a deleted directory. Best effort:
// the runtime's scan removes the containers of a site that no longer exists
// anyway.
func (a *API) stopContainersBeforeDelete(site *store.Site) {
	if site.Meta.Mode != store.ModeContainer {
		return
	}
	if rt, ok := containerRuntime(); ok {
		if err := rt.Stop(site.ViewID); err != nil {
			a.log.Error("stop containers before delete", "id", site.ViewID, "err", err)
		}
	}
}

// ---- API: /api/sites/{editID}/containers/... ----

// errNotContainerSite is the answer to a request about the containers of a
// site that has none.
var errNotContainerSite = &apiError{409, `this site is not in container mode; set "mode": "container" first`}

func (a *API) requireContainerSite(w http.ResponseWriter, site *store.Site) (ext.ContainerRuntime, bool) {
	rt, ok := containerRuntime()
	if !ok {
		writeError(w, errNoContainers.code, errNoContainers.msg)
		return nil, false
	}
	if site.Meta.Mode != store.ModeContainer {
		writeError(w, errNotContainerSite.code, errNotContainerSite.msg)
		return nil, false
	}
	return rt, true
}

// containerAction handles start, stop and restart. Start and restart are
// re-checked against the plan, exactly like entering the mode: a site that
// entered container mode on a plan the owner has since left must not be
// restartable by hand.
func (a *API) containerAction(w http.ResponseWriter, r *http.Request, site *store.Site) {
	rt, ok := a.requireContainerSite(w, site)
	if !ok {
		return
	}
	action := r.PathValue("action")
	switch action {
	case "start", "restart":
		if err := containerModeAllowed(site); err != nil {
			respondErr(w, err)
			return
		}
	case "stop":
	default:
		writeError(w, 404, "unknown action: use start, stop or restart")
		return
	}
	err := a.st.Update(site, func(m *store.Meta) error {
		if m.Mode != store.ModeContainer {
			return errNotContainerSite // it left the mode since the request read it
		}
		if m.Container == nil {
			m.Container = &store.ContainerMeta{}
		}
		switch action {
		case "start", "restart":
			m.Container.Enabled = true
			// A bump, even for start: a project that failed on this very
			// compose file is only retried when something changes, and the
			// customer pressing Start is that something.
			m.Container.RestartSeq++
			m.Container.Status = store.ContainerStarting
			m.Container.Message = ""
		case "stop":
			m.Container.Enabled = false
		}
		return nil
	})
	if err != nil {
		respondErr(w, err)
		return
	}
	if action == "stop" {
		if err := rt.Stop(site.ViewID); err != nil {
			ae := a.notStopped(site, err, "the containers could not be stopped; the runtime will retry")
			if ae.code == 409 {
				// It runs on, so it is wanted, as what it is: nothing starts it again.
				if err := a.st.Update(site, func(m *store.Meta) error {
					if m.Container != nil && m.Mode == store.ModeContainer {
						m.Container.Enabled = true
					}
					return nil
				}); err != nil {
					a.log.Error("want the containers again after a refused stop", "id", site.ViewID, "err", err)
				}
			}
			writeError(w, ae.code, ae.msg)
			return
		}
	} else {
		rt.Kick(site.ViewID)
	}
	noteOf(r).detail = action
	a.log.Info("container action", "id", site.ViewID, "owner", site.Meta.OwnerAccountID, "action", action)
	writeJSON(w, 202, a.payloadFor(r, site))
}

// maxLogTail bounds how much of a service's log one request returns.
const maxLogTail = 1000

func (a *API) containerLogs(w http.ResponseWriter, r *http.Request, site *store.Site) {
	rt, ok := a.requireContainerSite(w, site)
	if !ok {
		return
	}
	tail := 200
	if v := r.URL.Query().Get("tail"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeError(w, 400, "tail must be a positive number")
			return
		}
		tail = min(n, maxLogTail)
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	out, err := rt.Logs(ctx, site.ViewID, r.PathValue("service"), tail)
	if err != nil {
		writeError(w, 404, err.Error())
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.Write([]byte(out))
}

// containerStats answers what the site's running services use — memory,
// CPU, processes and public traffic — as the runtime last measured it. Its
// own route, not the site payload: MCP clients cache that one's schema. A
// rate not yet measured (one sample so far) is null.
func (a *API) containerStats(w http.ResponseWriter, r *http.Request, site *store.Site) {
	rt, ok := a.requireContainerSite(w, site)
	if !ok {
		return
	}
	out := map[string]any{"sampled_at": nil, "services": []any{}, "web": nil}
	if u, ok := rt.Usage(site.ViewID); ok {
		out["sampled_at"] = u.At.UTC()
		services := make([]map[string]any, 0, len(u.Services))
		for _, s := range u.Services {
			services = append(services, map[string]any{
				"name": s.Name, "memory_bytes": s.MemoryBytes, "memory_limit_bytes": s.MemoryLimitBytes,
				"cpu": s.CPU, "cpu_limit": s.CPULimit, "pids": s.Pids, "pids_limit": s.PidsLimit,
				"in_bps": s.In, "out_bps": s.Out,
			})
		}
		out["services"] = services
		if u.Web != nil {
			out["web"] = map[string]any{"in_bps": u.Web.In, "out_bps": u.Web.Out}
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, 200, out)
}

// containerPayload is the container half of the site payload.
func (a *API) containerPayload(site *store.Site) map[string]any {
	_, available := containerRuntime()
	out := map[string]any{"available": available, "compose_file": store.ComposeFile}
	c := site.Meta.Container
	if c == nil {
		out["enabled"] = false
		out["status"] = store.ContainerStopped
		out["services"] = []any{}
		return out
	}
	out["enabled"] = c.Enabled
	out["status"] = c.Status
	out["message"] = c.Message
	services := make([]map[string]any, 0, len(c.Services))
	for _, s := range c.Services {
		ports := s.Ports
		if ports == nil {
			ports = []int{}
		}
		services = append(services, map[string]any{
			"name": s.Name, "image": s.Image, "egress": s.Egress,
			"volumes": s.Volumes, "ports": ports, "state": s.State,
		})
	}
	out["services"] = services
	if len(c.Notes) > 0 {
		out["notes"] = c.Notes
	}
	if c.ObservedAt != nil {
		out["observed_at"] = c.ObservedAt
	}
	return out
}

// ---- ext.SiteService: what the runtime reads and reports ----

func (s siteService) containerSiteOf(site *store.Site) ext.ContainerSite {
	cs := ext.ContainerSite{
		ViewID:    site.ViewID,
		Owner:     site.Meta.OwnerAccountID,
		Container: site.Meta.Mode == store.ModeContainer,
		Expired:   site.Meta.Expired(time.Now()),
		Locked:    site.Meta.IsLocked(),
		Deleted:   site.Meta.Deleting(),
		MaxBytes:  s.a.st.EffMaxBytes(site),
		Name:      site.Meta.Name,
	}
	cs.AccountCap, cs.AccountOthers = s.a.st.AccountUsage(site)
	if c := site.Meta.Container; c != nil {
		cs.Enabled = c.Enabled
		cs.RestartSeq = c.RestartSeq
		cs.Observed = observedOf(c)
		cs.Restoring = c.Restoring
		for name, l := range c.Limits {
			if cs.Limits == nil {
				cs.Limits = map[string]ext.ContainerLimits{}
			}
			cs.Limits[name] = extLimits(l)
		}
	}
	if cs.Container {
		b, err := s.a.st.ReadCompose(site)
		switch {
		case err == nil:
			cs.Compose = b
		case errors.Is(err, store.ErrNotFound):
			cs.ComposeErr = store.ComposeFile + " is missing from the site's root"
		case errors.Is(err, store.ErrTooLarge):
			cs.ComposeErr = fmt.Sprintf("%s is larger than %d KB", store.ComposeFile, store.MaxComposeBytes>>10)
		case errors.Is(err, store.ErrBadPath):
			cs.ComposeErr = store.ComposeFile + " is not a regular file"
		default:
			cs.ComposeErr = "could not read " + store.ComposeFile + ": " + err.Error()
		}
	}
	return cs
}

func (s siteService) ContainerSites() ([]ext.ContainerSite, error) {
	sites, err := s.a.st.AllSites()
	if err != nil {
		return nil, err
	}
	var out []ext.ContainerSite
	for _, site := range sites {
		if site.Meta.Mode == store.ModeContainer {
			out = append(out, s.containerSiteOf(site))
		}
	}
	return out, nil
}

func (s siteService) ContainerSite(viewID string) (ext.ContainerSite, error) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return ext.ContainerSite{}, mapSiteGone(err, viewID)
	}
	return s.containerSiteOf(site), nil
}

func (s siteService) PrepareVolume(viewID, folder string) (string, error) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return "", mapSiteGone(err, viewID)
	}
	if _, err := s.setAsideLinks(site); err != nil {
		return "", err
	}
	return s.a.st.PrepareVolume(site, folder)
}

func (s siteService) PrepareMountPoint(viewID, folder, sub string) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	// As before the volume itself is made (PrepareVolume).
	if _, err := s.setAsideLinks(site); err != nil {
		return err
	}
	return s.a.st.PrepareMountPoint(site, folder, sub)
}

func (s siteService) ReplaceVolume(viewID, name, from, keep string) error {
	return s.onVolume(viewID, func(site *store.Site) error { return s.a.st.ReplaceVolume(site, name, from, keep) })
}

func (s siteService) CheckVolumeCopy(viewID, name, from string) error {
	return s.onVolume(viewID, func(site *store.Site) error { return s.a.st.CheckVolumeCopy(site, name, from) })
}

func (s siteService) ReserveVolume(viewID, name string) error {
	return s.onVolume(viewID, func(site *store.Site) error { return s.a.st.ReserveVolume(site, name) })
}

func (s siteService) TakeVolume(viewID, name, to string) error {
	return s.onVolume(viewID, func(site *store.Site) error { return s.a.st.TakeVolume(site, name, to) })
}

// onVolume runs fn, an operation on one of the site's folders as a whole, and
// answers its refusals as the seam's.
func (s siteService) onVolume(viewID string, fn func(site *store.Site) error) error {
	site, err := s.a.st.ByViewID(viewID)
	if err == nil {
		err = fn(site)
	}
	if errors.Is(err, store.ErrNotContainerSite) {
		return fmt.Errorf("%w: %s", ext.ErrNotContainerSite, viewID)
	}
	return mapSiteErr(err, viewID)
}

var _ ext.DatabaseRestores = siteService{}

func (s siteService) PendingDatabases(viewID string) ([]ext.PendingDatabase, error) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return nil, mapSiteGone(err, viewID)
	}
	list, err := s.a.st.PendingDatabases(site)
	var out []ext.PendingDatabase
	for _, d := range list {
		out = append(out, ext.PendingDatabase{Service: d.Service, Kind: d.Kind, Path: d.Path, Bytes: d.Bytes, At: d.At, Note: d.Note})
	}
	return out, err
}

func (s siteService) NewDatabaseFolder(viewID, service string, f ext.DatabaseFolder) (string, error) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return "", mapSiteGone(err, viewID)
	}
	return s.a.st.NewDatabaseFolder(site, service, store.DatabaseFolder(f))
}

func (s siteService) SwapDatabaseFolder(viewID, service string, f ext.DatabaseFolder) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	return mapSiteGone(s.a.st.SwapDatabaseFolder(site, service, store.DatabaseFolder(f)), viewID)
}

func (s siteService) GiveUpDatabase(viewID, service, note string) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	return mapSiteGone(s.a.st.GiveUpDatabase(site, service, note), viewID)
}

func (s siteService) SetAsideDatabase(viewID, service, note string) (string, error) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return "", mapSiteGone(err, viewID)
	}
	kept, err := s.a.st.SetAsideDatabase(site, service, note)
	return kept, mapSiteGone(err, viewID)
}

func (s siteService) ForgetDatabaseNotes(viewID string) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	return mapSiteGone(s.a.st.ForgetDatabaseNotes(site), viewID)
}

func (s siteService) SetAsideLinks(viewID string) (int, error) {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return 0, mapSiteGone(err, viewID)
	}
	return s.setAsideLinks(site)
}

func (s siteService) setAsideLinks(site *store.Site) (int, error) {
	links, err := s.a.st.SetAsideLinks(site)
	for _, l := range links {
		// No app can have made one there. For the operator this line is the
		// sign that somebody led the runtime out of the site, or tried to.
		s.a.log.Warn("containers: a link at the top of a site's files was set aside", "id", site.ViewID, "name", l.Name, "target", l.Target)
	}
	return len(links), err
}

func (s siteService) SetContainerState(viewID string, st ext.ContainerState) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	now := time.Now().UTC()
	err = s.a.st.UpdateObserved(site, func(m *store.Meta) error {
		if m.Container == nil {
			m.Container = &store.ContainerMeta{}
		}
		c := m.Container
		c.Status = st.Status
		c.Message = st.Message
		c.AppliedHash = st.AppliedHash
		c.AppliedSeq = st.AppliedSeq
		c.AppliedAt = nil
		if !st.AppliedAt.IsZero() {
			at := st.AppliedAt.UTC()
			c.AppliedAt = &at
		}
		c.RanHash = st.RanHash
		c.Services = make([]store.ContainerService, 0, len(st.Services))
		for _, sv := range st.Services {
			c.Services = append(c.Services, store.ContainerService{
				Name: sv.Name, Image: sv.Image, Egress: sv.Egress, Volumes: sv.Volumes,
				Ports: slices.Clone(sv.Ports), State: sv.State, Host: sv.Host, Limits: storeLimits(sv.Limits),
				Unbroken:   sv.Unbroken,
				NoReplica:  sv.NoReplica,
				Checkpoint: sv.Checkpoint,
			})
		}
		c.Notes = slices.Clone(st.Notes)
		c.ObservedAt = &now
		return nil
	})
	return mapSiteGone(err, viewID)
}

func (s siteService) SyncContainerEndpoints(viewID string, endpoints []string) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	return mapSiteGone(s.a.st.SyncAddresses(site, endpoints), viewID)
}

func observedOf(c *store.ContainerMeta) ext.ContainerState {
	st := ext.ContainerState{Status: c.Status, Message: c.Message, AppliedHash: c.AppliedHash, AppliedSeq: c.AppliedSeq, RanHash: c.RanWith(), Notes: slices.Clone(c.Notes)}
	if c.AppliedAt != nil {
		st.AppliedAt = *c.AppliedAt
	}
	for _, sv := range c.Services {
		st.Services = append(st.Services, ext.ContainerService{
			Name: sv.Name, Image: sv.Image, Egress: sv.Egress, Volumes: sv.Volumes,
			Ports: slices.Clone(sv.Ports), State: sv.State, Host: sv.Host, Limits: extLimits(sv.Limits),
			Unbroken:   sv.Unbroken,
			NoReplica:  sv.NoReplica,
			Checkpoint: sv.Checkpoint,
		})
	}
	return st
}

func (s siteService) SetContainerLimits(viewID string, limits map[string]ext.ContainerLimits) error {
	site, err := s.a.st.ByViewID(viewID)
	if err != nil {
		return mapSiteGone(err, viewID)
	}
	err = s.a.st.Update(site, func(m *store.Meta) error {
		var keep map[string]store.ContainerLimits
		for name, l := range limits {
			if l == (ext.ContainerLimits{}) {
				continue
			}
			if keep == nil {
				keep = map[string]store.ContainerLimits{}
			}
			keep[name] = storeLimits(l)
		}
		if m.Container == nil {
			if keep == nil {
				return nil
			}
			m.Container = &store.ContainerMeta{}
		}
		m.Container.Limits = keep
		return nil
	})
	return mapSiteGone(err, viewID)
}

// RestartContainers asks every container site that should run to start
// again (ext.SiteService): a cluster's fresh writer, whose projects the old
// writer stopped, each keeping what it had applied.
func (s siteService) RestartContainers() (int, error) {
	sites, err := s.a.st.AllSites()
	if err != nil {
		return 0, err
	}
	now := time.Now()
	ids := make([]string, 0, len(sites))
	for _, site := range sites {
		if shouldRun(site.Meta, now) {
			ids = append(ids, site.ViewID)
		}
	}
	return s.restartContainers(ids)
}

// RestartContainerSites is RestartContainers for the named sites only: what
// an aborted switchover's pause stopped (ext.SiteService).
func (s siteService) RestartContainerSites(viewIDs []string) (int, error) {
	return s.restartContainers(viewIDs)
}

// shouldRun reports whether a site is a container project that should run
// now: enabled, not locked, not expired.
func shouldRun(m store.Meta, now time.Time) bool {
	return m.Mode == store.ModeContainer && m.Container != nil && m.Container.Enabled &&
		!m.IsLocked() && !m.Expired(now)
}

// errNoRestart is restartContainers' mutate declining a site that should
// not run (any more): nothing is written.
var errNoRestart = errors.New("httpapi: not a project that should run")

// restartContainers moves the restart sequence of each named site that
// should run, decided again under its lock from meta.json, and kicks the
// runtime for it. updated_at stays: the restart is the cluster's, not a
// change to the site. A site that is gone or should not run is skipped; an
// error on one site does not stop the others, and the errors are returned
// together with how many sites moved.
func (s siteService) restartContainers(viewIDs []string) (int, error) {
	rt, hasRT := containerRuntime()
	n := 0
	var errs []error
	for _, id := range viewIDs {
		site, err := s.a.st.ByViewID(id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
			continue
		}
		err = s.a.st.UpdateObserved(site, func(m *store.Meta) error {
			if !shouldRun(*m, time.Now()) {
				return errNoRestart
			}
			m.Container.RestartSeq++
			m.Container.Status = store.ContainerStarting
			m.Container.Message = ""
			return nil
		})
		switch {
		case errors.Is(err, errNoRestart), errors.Is(err, store.ErrNotFound):
			continue
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
			continue
		}
		n++
		if hasRT {
			rt.Kick(id)
		}
	}
	return n, errors.Join(errs...)
}

func extLimits(l store.ContainerLimits) ext.ContainerLimits {
	return ext.ContainerLimits{MemoryMB: l.MemoryMB, CPUs: l.CPUs, Pids: l.Pids}
}

func storeLimits(l ext.ContainerLimits) store.ContainerLimits {
	return store.ContainerLimits{MemoryMB: l.MemoryMB, CPUs: l.CPUs, Pids: l.Pids}
}
