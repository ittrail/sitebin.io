//go:build ee

package containers

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/snapshots"
)

// A project's files are added up every few minutes, and it is stopped above
// its storage. What an app deleted and holds open is in no folder and so in no
// sum. With SITEBIN_CONTAINER_QUOTA the file system keeps the limit as well:
// the host's agent sets it (Config.Quotas), for Sitebin's container may not.
//
// The owner of a file may take it out of the limit, and every service runs as
// the files' owner. So the containers of a project with a limit also get a
// seccomp profile that refuses the calls for that.

// fileQuota is what the file system lets a project's files take.
type fileQuota struct{ bytes, entries int64 }

const (
	quotaTimeout = 2 * time.Minute // a project may have many files to go through
	fileBlock    = 4 << 10         // a file takes whole blocks of the disk

	// After a boot of the host Sitebin may be up before the agent.
	agentAgain = 2 * time.Second // it is asked again after this,
	agentTries = 30              // so many times, before that is worth a line in the log
)

// quotaOf is a project's limit on the file system. It is above the storage it
// may use, so that Sitebin's own check, which says why, always comes first: by
// a tenth, and by a block for every file it may have, as Sitebin adds up
// lengths and the file system blocks.
func quotaOf(cs ext.ContainerSite) fileQuota {
	storage := cs.MaxBytes
	if storage <= 0 || cs.AccountCap > 0 && cs.AccountCap < storage {
		storage = cs.AccountCap
	}
	if storage <= 0 {
		return fileQuota{}
	}
	n := int64(maxEntries(cs))
	return fileQuota{bytes: storage + storage/10 + n*fileBlock, entries: n + n/10}
}

// Quotas are the limits the file system keeps, set by the host's agent
// (snapshots.Client).
type Quotas interface {
	// SetQuota sets a site's limit; 0 and 0 take it away. all has everything
	// that is there count too: snapshots.ErrQuotaPart when that cannot be.
	SetQuota(ctx context.Context, viewID string, bytes, entries int64, all bool) error
	// QuotaSites are the sites that have a limit.
	QuotaSites(ctx context.Context) ([]string, error)
}

// siteQuota is what is known of one site's limit; the manager's lock is on
// all but turn.
type siteQuota struct {
	turn  chan struct{} // held while the agent is asked about the site
	kept  *fileQuota    // what the file system keeps, nil when that is not known
	whole bool          // it was tried to have all that is there count, since the last start
	said  bool          // a failure was logged
}

// confined reports whether a project's containers get the seccomp profile:
// its storage has a limit the file system is to keep.
func (m *Manager) confined(cs ext.ContainerSite) bool {
	return m.keepsQuotas() && storageCapped(m.keptCaps(cs))
}

// keepsQuotas reports whether the file system is to keep limits on this node.
// One that does not run the projects keeps none: what the writer sends must
// fit, whatever the plan is there by then.
func (m *Manager) keepsQuotas() bool {
	return m.cfg.Quotas != nil && m.cfg.KeepQuotas && m.writer()
}

// beforeConfined reports whether a project should be confined and has a
// container that is not.
func (m *Manager) beforeConfined(cs ext.ContainerSite, present []ContainerSummary) bool {
	return m.confined(cs) && slices.ContainsFunc(present, func(c ContainerSummary) bool { return c.Labels[labelConfined] == "" })
}

// setQuota brings the file system's limit for a site's files in line with the
// owner's plan, as both are now: one call at a time and site, each with the
// site read anew, so that none sets what another one has replaced. A site that
// runs no projects has no limit, and neither has one while this node's copy of
// a database is to be taken over: it must fit, and nothing runs before that is
// done. The start after it sets the limit again.
//
// With start, all that is there is gone through, since files may have come by a
// way that leaves them out. That happens once for each start: a running app
// could move folders ahead of it for as long as it goes. An error is an answer
// about the files, and the project must not start. When the agent does not
// answer it starts all the same: what Sitebin adds up still stops it.
func (m *Manager) setQuota(ctx context.Context, id string, start bool) error {
	if m.cfg.Quotas == nil {
		return nil
	}
	m.mu.Lock()
	s := m.quotas[id]
	if s == nil {
		s = &siteQuota{turn: make(chan struct{}, 1)}
		m.quotas[id] = s
	}
	m.mu.Unlock()
	select {
	case s.turn <- struct{}{}:
		defer func() { <-s.turn }()
	case <-ctx.Done():
		return nil
	}

	var q fileQuota
	if m.keepsQuotas() {
		switch cs, err := m.sites.ContainerSite(id); {
		case err == nil && cs.Container:
			waits, err := m.takeOverWaits(id)
			if err != nil {
				return nil // as below
			}
			if !waits {
				q = quotaOf(m.keptCaps(cs))
			}
		case err != nil && !errors.Is(err, ext.ErrSiteGone):
			return nil // read again at the next measurement
		}
	}
	none := q == fileQuota{}
	m.mu.Lock()
	all := !none && (start || !s.whole)
	same := s.kept != nil && *s.kept == q
	m.mu.Unlock()
	if same && !all {
		return nil
	}
	call, cancel := context.WithTimeout(ctx, quotaTimeout)
	defer cancel()
	err := m.cfg.Quotas.SetQuota(call, id, q.bytes, q.entries, all)
	part := errors.Is(err, snapshots.ErrQuotaPart)
	if none && errors.Is(err, snapshots.ErrNotFound) {
		err = nil // the site is gone, and its limit with it
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case err == nil || part:
		s.kept, s.whole = &q, !none
	default:
		s.kept, s.whole = nil, errors.Is(call.Err(), context.DeadlineExceeded)
	}
	if err == nil {
		s.said = false
	} else if !s.said && ctx.Err() == nil && !(none && errors.Is(err, snapshots.ErrNoQuota)) {
		s.said = true // said once, tried again at every measurement
		slog.Warn("containers: the file system does not keep a project's storage limit", "site", id, "err", err)
	}
	if part {
		return err
	}
	return nil
}

// takeOverWaits reports whether a copy of a database that is on this node is
// still to be put among the site's files.
func (m *Manager) takeOverWaits(id string) (bool, error) {
	if m.cfg.Node == "" {
		return false, nil
	}
	recs := dbreplica.ListSite(m.dataDir, id)
	if recs.Err != nil {
		return false, recs.Err
	}
	asked, err := dbreplica.ListUses(m.dataDir, id)
	return len(recs.Records)+len(asked) > 0, err
}

// quotaLoop keeps the limits in line with the plans, beside the scans: no
// answer of the agent's holds up the measurement that stops a project. Where
// limits are not kept, those of an earlier time are taken away; when the
// setting is off, that is all, once.
func (m *Manager) quotaLoop(ctx context.Context) {
	if m.cfg.Quotas == nil {
		return
	}
	tries := 0 // since the agent was there last
	for {
		wait := quotaEvery
		switch err := m.setQuotas(ctx); {
		case errors.Is(err, snapshots.ErrNoAgent):
			if wait = agentAgain; tries >= agentTries {
				wait = retryAfter
			}
			if tries == agentTries && ctx.Err() == nil {
				slog.Warn("containers: the host's agent does not answer, so the storage limits on the file system stay as they are", "err", err)
			}
			tries++
		case err != nil:
			wait, tries = retryAfter, 0
		case !m.cfg.KeepQuotas:
			return
		default:
			tries = 0
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// setQuotas sets every project's limit, a stopped one's too: an upload to it
// must not meet the limit of an earlier plan. What has a limit and is no
// project here loses it. An error says that this has to be done again soon:
// the agent did not say which sites have one. When it is not there at all,
// no site is asked for.
func (m *Manager) setQuotas(ctx context.Context) error {
	var ids []string
	if m.keepsQuotas() {
		all, err := m.sites.ContainerSites()
		if err != nil {
			slog.Error("containers: list sites", "err", err)
			return err
		}
		for _, cs := range all {
			ids = append(ids, cs.ViewID)
		}
	}
	call, cancel := context.WithTimeout(ctx, quotaTimeout)
	limited, err := m.cfg.Quotas.QuotaSites(call)
	cancel()
	if errors.Is(err, snapshots.ErrNoAgent) {
		return err
	}
	for _, id := range limited {
		if !slices.Contains(ids, id) {
			m.mu.Lock()
			if s := m.quotas[id]; s != nil {
				s.kept = nil // the agent knows better
			}
			m.mu.Unlock()
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if ctx.Err() == nil {
			m.setQuota(ctx, id, false)
		}
	}
	if errors.Is(err, snapshots.ErrNotFound) || errors.Is(err, snapshots.ErrNoQuota) {
		return nil // an agent of an earlier version, and a file system without quotas, have no limits to take away
	}
	return err
}

// dockerSeccomp is Docker's default profile, unchanged: seccomp/default.json
// of github.com/moby/profiles at 9ee3204f0d0c (Apache License 2.0). Take the
// newest with a release.
//
//go:embed seccomp-docker.json
var dockerSeccomp []byte

// refusedIoctls take a file out of its project (FS_IOC_FSSETXATTR), or let a
// folder's new files start outside it (FS_IOC_SETFLAGS and FS_IOC32_SETFLAGS).
var refusedIoctls = []uint32{0x401c5820, 0x40086602, 0x40046602}

// maskedRule allows the requests that are value where mask has a bit.
type maskedRule struct{ mask, value uint32 }

// allowedIoctls are rules for every request but the refused: the kernel reads
// the low 32 bits alone, so a request is another one only where one of them
// differs. Each half of the numbers without a refused one in it is one rule.
func allowedIoctls(refused []uint32) []maskedRule {
	var rules []maskedRule
	var split func(bit int, r maskedRule, left []uint32)
	split = func(bit int, r maskedRule, left []uint32) {
		if len(left) == 0 {
			rules = append(rules, r)
			return
		}
		if bit < 0 {
			return
		}
		b := uint32(1) << bit
		for _, v := range []uint32{0, b} {
			in := slices.DeleteFunc(slices.Clone(left), func(x uint32) bool { return x&b != v })
			split(bit-1, maskedRule{r.mask | b, r.value | v}, in)
		}
	}
	split(31, maskedRule{}, refused)
	return rules
}

// confine gives a container of a project the seccomp profile, and the label
// that says so.
func confine(body *CreateBody) error {
	profile, err := seccompProfile()
	if err != nil {
		return err
	}
	body.HostConfig.SecurityOpt = append(body.HostConfig.SecurityOpt, profile)
	body.Labels[labelConfined] = "1"
	return nil
}

// seccompProfile is Docker's default profile without the refused ioctls, as
// a container's SecurityOpt takes it. Docker's own refuses file_setattr, the
// newer call for the same, by not naming it.
var seccompProfile = sync.OnceValues(func() (string, error) {
	var p map[string]any
	if err := json.Unmarshal(dockerSeccomp, &p); err != nil {
		return "", err
	}
	calls, _ := p["syscalls"].([]any)
	found := 0
	for _, c := range calls {
		rule, _ := c.(map[string]any)
		names, _ := rule["names"].([]any)
		if slices.Contains(names, any("file_setattr")) {
			return "", errors.New("Docker's profile allows file_setattr")
		}
		if kept := slices.DeleteFunc(slices.Clone(names), func(n any) bool { return n == "ioctl" }); len(kept) != len(names) {
			if rule["args"] != nil || rule["includes"] != nil || rule["excludes"] != nil || rule["action"] != "SCMP_ACT_ALLOW" {
				return "", errors.New("Docker's profile has conditions for ioctl")
			}
			rule["names"] = kept
			found++
		}
	}
	if found != 1 {
		return "", fmt.Errorf("Docker's profile names ioctl in %d rules", found)
	}
	for _, r := range allowedIoctls(refusedIoctls) {
		calls = append(calls, map[string]any{
			"names": []string{"ioctl"}, "action": "SCMP_ACT_ALLOW",
			"args": []any{map[string]any{"index": 1, "value": r.mask, "valueTwo": r.value, "op": "SCMP_CMP_MASKED_EQ"}},
		})
	}
	p["syscalls"] = calls
	b, err := json.Marshal(p)
	return "seccomp=" + string(b), err
})
