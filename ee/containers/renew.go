//go:build ee

package containers

import (
	"context"
	"log/slog"
	"slices"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Docker looks a container's folders up again whenever it restarts it by
// itself, and follows a link it finds there. The core keeps links out of the
// top of a site's files, where the folders are. But a container an earlier
// version created may have been restarted into where a link led then, and it
// stays there. So every running project from before is created again, once,
// through PrepareVolume. So is one whose containers lack the seccomp profile
// they should have (see quota.go).

// Timings of it. Vars so the tests can shorten them.
var (
	renewEvery = 10 * time.Second // between two projects
	renewPull  = 5 * time.Minute  // for the images it lacks
	appGrace   = 10 * time.Second // as ContainerRemove gives every container
	dbGrace    = time.Minute      // a database writes out what it holds
	renewLater = 24 * time.Hour   // for a file this version refuses
)

// renewal is one project to create again.
type renewal struct {
	link      bool // a link was found: it does not wait for its turn
	notBefore time.Time
}

// beforeVolumes reports whether a project mounts a folder and has a container
// of an earlier version, which carries no labelVolumes.
func beforeVolumes(cs ext.ContainerSite, present []ContainerSummary) bool {
	return slices.ContainsFunc(cs.Observed.Services, func(sv ext.ContainerService) bool { return len(sv.Volumes) > 0 }) &&
		slices.ContainsFunc(present, func(c ContainerSummary) bool { return c.Labels[labelVolumes] == "" })
}

// setAsideLinks takes the links at the top of every site's files away whose
// project should run, and queues a running one that had any. The full scan
// asks before it starts anything.
func (m *Manager) setAsideLinks(all []ext.ContainerSite) {
	for _, cs := range all {
		if !wanted(cs) {
			continue // its next start looks (PrepareVolume)
		}
		n, err := m.sites.SetAsideLinks(cs.ViewID)
		if err != nil {
			slog.Error("containers: look for links", "site", cs.ViewID, "err", err)
		}
		if n > 0 && runs(cs.Observed) {
			m.queueRenewal(cs.ViewID, true)
		}
	}
}

func (m *Manager) queueRenewal(id string, link bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.renewals[id]
	if link && !r.link {
		r = renewal{link: true}
	} else if ok {
		return
	}
	m.renewals[id] = r
}

func (m *Manager) postponeRenewal(id string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if r, ok := m.renewals[id]; ok {
		r.notBefore = m.now().Add(d)
		m.renewals[id] = r
	}
}

// claimRenewal reports whether the project's turn to be created again is now,
// and takes the turn, which renewed ends. There is one at a time on the
// instance, with a pause after each, so an update does not take every app away
// at once.
func (m *Manager) claimRenewal(id string) bool {
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.renewals[id]
	if !ok || m.renewing || now.Before(r.notBefore) || (!r.link && now.Before(m.nextRenew)) {
		return false
	}
	m.renewing = true
	return true
}

func (m *Manager) renewed() {
	next := m.now().Add(renewEvery)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.renewing, m.nextRenew = false, next
}

// renew creates a running project's containers again. What a start needs is
// looked at first: the runtime, its file, the default limits, the plan, its
// storage and the images. While one of them cannot be had it runs on, and has
// its turn later. One that turns out to be over its plan or its storage is
// refused as at any start (apply). Its containers are stopped one after
// another, the databases last and with time to write out what they hold. The
// caller holds the site lock.
func (m *Manager) renew(ctx context.Context, cs ext.ContainerSite) {
	id := cs.ViewID
	// Before the state it records says that the project does not run: with that
	// goes what was found of its databases since.
	cs.Observed.Services = m.upToDate(id, cs.Observed)
	m.mu.Lock()
	link, serr := m.renewals[id].link, m.setupErr
	m.mu.Unlock()
	later := func(why string, err error, d time.Duration) {
		m.postponeRenewal(id, d)
		slog.Warn("containers: a project of an earlier version is not created again yet", "site", id, "reason", why, "err", err, "again_in", d)
	}
	spec, err := Parse(cs.Compose)
	if err == nil {
		err = spec.checkDataPaths()
	}
	if err != nil && !link {
		// Its next start says so to its owner. An app that runs is not ended
		// for that by an update.
		later("this version refuses its compose file", err, renewLater)
		// One that has to save its data before that is told now.
		if only, lerr := m.dataOnlyInDocker(ctx, id); lerr != nil {
			later("the containers could not be looked at", lerr, retryAfter)
		} else if msg := err.Error() + ". " + saveFirst; only && cs.Observed.Message != msg {
			cs.Observed.Message = msg
			m.report(id, cs.Observed)
		}
		return
	}
	if serr != nil {
		later("the container runtime is not available", serr, retryAfter)
		return
	}
	if !m.limits.Known() {
		later("the default limits are unknown", m.limits.Err(), retryAfter)
		return
	}
	if _, err := m.capFor(cs.Owner); err != nil {
		later("the plan could not be checked", err, retryAfter)
		return
	}
	if storageCapped(m.keptCaps(cs)) {
		if _, ok := m.sites.Info(id); !ok {
			later("its storage could not be measured", nil, retryAfter)
			return
		}
	}
	if m.endForRenewal(ctx, cs, spec, link, later) {
		// Its containers are gone: a failure from here on is tried again.
		cs.Observed.AppliedHash = ""
		m.apply(ctx, cs, composeHash(cs))
	}
}

// endForRenewal pulls what the project's file needs and then stops its
// containers, and reports whether they are to be created again: nobody stopped
// the project meanwhile, and an image that cannot be had leaves it running
// (later).
func (m *Manager) endForRenewal(ctx context.Context, cs ext.ContainerSite, spec *Spec, link bool, later func(string, error, time.Duration)) bool {
	id := cs.ViewID
	// Registered like an apply, so Stop and Suspend end every wait in here.
	ctx, done, ok := m.beginApply(ctx, id, applyTimeout)
	if !ok {
		return false
	}
	defer done()
	if spec != nil {
		pulling, cancel := context.WithTimeout(ctx, renewPull)
		err := m.pullImages(pulling, spec)
		cancel()
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			later("an image could not be pulled", err, retryAfter)
			return false
		}
	}
	list, err := m.siteContainers(ctx, id)
	if err != nil {
		later("the containers could not be listed", err, retryAfter)
		return false
	}
	slog.Info("containers: creating a project of an earlier version again, once", "site", id, "owner", cs.Owner, "link", link)
	// Without the applied file, so that whatever ends this in the middle
	// leaves a project that is started again.
	cs.Observed.Status, cs.Observed.AppliedHash = store.ContainerStarting, ""
	m.report(id, cs.Observed)
	m.stopContainers(ctx, id, list)
	return ctx.Err() == nil
}
