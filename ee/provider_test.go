//go:build ee

package ee

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
)

// --- fakes ---

type fakeSites struct {
	// stateSet is told what SetContainerState is asked to write.
	stateSet  func(id string, st ext.ContainerState)
	infos     map[string]ext.SiteInfo
	linkOwner map[string]string
	// ownerErrs fails SiteOwner for the listed site ids.
	ownerErrs map[string]error
	// adminErrs fails SiteAdmins for the listed site ids.
	adminErrs map[string]error
	deleted   []string
	rotated   []string
	quotas    map[string]ext.CreateGrant
	// applyErrs fails ApplyQuota for the listed site ids, so a test can make a
	// restamp succeed for some of an account's sites and fail for others.
	applyErrs map[string]error
	// allErr fails All(), so a test can check the console reports an
	// enumeration failure instead of rendering an empty instance.
	allErr error
	// deleteErrs fails Delete for the listed site ids, so a test can make an
	// account erasure stop half-way and check what is kept.
	deleteErrs map[string]error
	// remains makes a delete of the listed site ids leave something behind:
	// the folder named.
	remains map[string]string
	// zones is the fake account-zone registry: account -> zone -> verified.
	// zonesReleased records whose zones ReleaseZones was asked to drop.
	zones         map[string]map[string]bool
	zonesReleased []string
	// expirySet records what SetExpiry was asked to write, including nil.
	expirySet map[string]*time.Time
	// forceDeleted records ForceDelete calls; lockErrs fails SetLock and
	// ReleaseLock for the listed site ids.
	forceDeleted []string
	lockErrs     map[string]error
	// reports is what Reports lists; cleared records ClearFindings calls.
	reports []ext.AbuseReport
	cleared []string
	// retention is the lock retention the fake computes purge dates with
	// (0: none, as a store nobody configured); holds records SetHold calls.
	retention time.Duration
	holds     []string
	// containers are the container sites ContainerSites lists;
	// SetContainerLimits writes their Limits.
	containers []ext.ContainerSite
	// adopt is the state of the OwnershipSites methods adopt_test.go fakes.
	adopt     *adoptFake
	adoptOnce sync.Once
	// xfer is the state of the fake TransferSite (transfer_accept_test.go).
	xfer *xferFake
	// infoCalls counts Info per site (Info walks a site's files in the real
	// core); the fake's own reads do not count.
	infoMu    sync.Mutex
	infoCalls map[string]int
	// adminBy records who each SetAdmins call was made for (share_test.go).
	adminBy []ext.ChangeBy
	// onSetAdmins, when set, runs at the start of every SetAdmins: a transfer
	// that lands between the handler's checks and the write.
	onSetAdmins func(id string)
	// ownersErr fails SiteOwners (the loop's walk over every site).
	ownersErr error
	// onAdmins, when set, runs at the start of every SiteAdmins read.
	onAdmins func(id string)
	// conflictsErr fails HostConflicts.
	conflictsErr error
	// onTransferRecord, when set, receives the line the core records for a
	// transfer ("from <sender> to <recipient>").
	onTransferRecord func(id string, e provenance.Entry)
	// onOwner, when set, runs at the start of every SiteOwner read.
	onOwner func(id string)
	// onGuarded, when set, runs at the start of every owner-guarded write
	// (RotateEditPasswordIfOwner, SetNameIfOwner, UpdateTagsIfOwner): a
	// transfer that lands between the handler's check and the write.
	onGuarded func(id string)
	// restartMu guards the restart calls: restarts counts RestartContainers,
	// restartedSites records each RestartContainerSites list, and
	// restartErr fails both.
	restartMu      sync.Mutex
	restarts       int
	restartedSites [][]string
	restartErr     error
}

func (s *fakeSites) Info(id string) (ext.SiteInfo, bool) {
	s.infoMu.Lock()
	if s.infoCalls == nil {
		s.infoCalls = map[string]int{}
	}
	s.infoCalls[id]++
	s.infoMu.Unlock()
	return s.info(id)
}

// info is Info without the count, for the fake's own methods.
func (s *fakeSites) info(id string) (ext.SiteInfo, bool) {
	i, ok := s.infos[id]
	if ok && i.Owner == "" {
		i.Owner = s.linkOwner[id]
	}
	return i, ok
}

// SiteOwner and DeleteSiteIfOwner are the core's ext.OwnershipSites methods
// the account pages use; the rest of that interface is not faked here.
func (s *fakeSites) SiteOwner(id string) (string, error) {
	if s.onOwner != nil {
		s.onOwner(id)
	}
	if s.ownerErrs[id] != nil {
		return "", s.ownerErrs[id]
	}
	i, ok := s.info(id)
	if !ok {
		return "", fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	return i.Owner, nil
}

// SiteAdmins is the admins in the fake's info, or ErrSiteGone.
func (s *fakeSites) SiteAdmins(id string) ([]ext.SiteAdmin, error) {
	if s.onAdmins != nil {
		s.onAdmins(id)
	}
	if s.adminErrs[id] != nil {
		return nil, s.adminErrs[id]
	}
	i, ok := s.info(id)
	if !ok {
		return nil, fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	return i.Admins, nil
}

func (s *fakeSites) DeleteSiteIfOwner(id, owner string) error {
	i, ok := s.info(id)
	if !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if owner == "" || i.Owner != owner {
		return fmt.Errorf("%w: %s", ext.ErrNotOwner, id)
	}
	return s.Delete(id)
}

// linkOwned links the ownership marker AND makes the account the site's meta
// owner, as a site created by that account has both.
func linkOwned(p *provider, acc *account.Account, id string) error {
	if o, ok := p.host.Sites().(interface{ setOwner(id, owner string) }); ok {
		o.setOwner(id, acc.ID)
	}
	return p.accounts.LinkSite(acc, id)
}

func (s *fakeSites) setOwner(id, owner string) {
	if s.linkOwner == nil {
		s.linkOwner = map[string]string{}
	}
	s.linkOwner[id] = owner
}

// The runtime's half of the container seam is exercised against its own
// fake in ee/containers; the provider tests reach only what the admin
// console's Containers tab reads and writes: the list (containers) and the
// operator's limits.
func (s *fakeSites) ContainerSites() ([]ext.ContainerSite, error) { return s.containers, nil }
func (s *fakeSites) ContainerSite(id string) (ext.ContainerSite, error) {
	for _, cs := range s.containers {
		if cs.ViewID == id {
			return cs, nil
		}
	}
	if _, ok := s.infos[id]; ok {
		return ext.ContainerSite{ViewID: id}, nil // the real one answers Container=false for any site
	}
	return ext.ContainerSite{}, fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
}
func (s *fakeSites) SetAsideLinks(string) (int, error) { return 0, nil }

var errNoVolumes = errors.New("no volumes")

func (s *fakeSites) PrepareVolume(string, string) (string, error) {
	return "", errNoVolumes
}
func (s *fakeSites) ReplaceVolume(string, string, string, string) error { return errNoVolumes }
func (s *fakeSites) CheckVolumeCopy(string, string, string) error       { return errNoVolumes }
func (s *fakeSites) ReserveVolume(string, string) error                 { return errNoVolumes }
func (s *fakeSites) TakeVolume(string, string, string) error            { return errNoVolumes }
func (s *fakeSites) SetContainerState(id string, st ext.ContainerState) error {
	if s.stateSet != nil {
		s.stateSet(id, st)
	}
	return nil
}
func (s *fakeSites) PrepareMountPoint(string, string, string) error { return nil }
func (s *fakeSites) SyncContainerEndpoints(string, []string) error  { return nil }
func (s *fakeSites) SetContainerLimits(id string, l map[string]ext.ContainerLimits) error {
	for i := range s.containers {
		if s.containers[i].ViewID == id {
			s.containers[i].Limits = l
			return nil
		}
	}
	return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
}
func (s *fakeSites) RestartContainers() (int, error) {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.restarts++
	if s.restartErr != nil {
		return 0, s.restartErr
	}
	return len(s.containers), nil
}
func (s *fakeSites) RestartContainerSites(ids []string) (int, error) {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	s.restartedSites = append(s.restartedSites, slices.Clone(ids))
	if s.restartErr != nil {
		return 0, s.restartErr
	}
	return len(ids), nil
}

// restartCalls is what the restart calls were, under their lock.
func (s *fakeSites) restartCalls() (all int, sites [][]string) {
	s.restartMu.Lock()
	defer s.restartMu.Unlock()
	return s.restarts, slices.Clone(s.restartedSites)
}
func (s *fakeSites) ClaimZone(acct, zone string) (ext.ZoneInfo, bool, error) {
	if s.zones == nil {
		s.zones = map[string]map[string]bool{}
	}
	if s.zones[acct] == nil {
		s.zones[acct] = map[string]bool{}
	}
	s.zones[acct][zone] = false
	return ext.ZoneInfo{Zone: zone, TXTName: "_sitebin-zone." + zone, TXTValue: "sitebin-zone=tok"}, false, nil
}
func (s *fakeSites) Zones(acct string) ([]ext.ZoneInfo, error) {
	var out []ext.ZoneInfo
	for z, v := range s.zones[acct] {
		out = append(out, ext.ZoneInfo{Zone: z, Verified: v, TXTName: "_sitebin-zone." + z, TXTValue: "sitebin-zone=tok"})
	}
	return out, nil
}
func (s *fakeSites) ReleaseZone(acct, zone string) error {
	if _, ok := s.zones[acct][zone]; !ok {
		return errors.New("not found")
	}
	delete(s.zones[acct], zone)
	return nil
}
func (s *fakeSites) ReleaseZones(acct string) error {
	s.zonesReleased = append(s.zonesReleased, acct)
	delete(s.zones, acct)
	return nil
}

func (s *fakeSites) All() ([]ext.SiteInfo, error) {
	if s.allErr != nil {
		return nil, s.allErr
	}
	out := make([]ext.SiteInfo, 0, len(s.infos))
	for _, i := range s.infos {
		out = append(out, i)
	}
	// map iteration is random; the console sorts, but a stable fake keeps the
	// tests' own expectations readable.
	sort.Slice(out, func(a, b int) bool { return out[a].ViewID < out[b].ViewID })
	return out, nil
}

func (s *fakeSites) CustomDomainCount() (int, error) {
	if s.allErr != nil {
		return 0, s.allErr
	}
	n := 0
	for _, i := range s.infos {
		n += len(i.Domains)
	}
	return n, nil
}

func (s *fakeSites) SetExpiry(id string, at *time.Time) error {
	info, ok := s.infos[id]
	if !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	info.ExpiresAt = at
	s.infos[id] = info
	if s.expirySet == nil {
		s.expirySet = map[string]*time.Time{}
	}
	s.expirySet[id] = at
	return nil
}

// SetName mirrors the real siteService: the core's one rule decides, and a
// site the fake has never seen is gone.
func (s *fakeSites) SetName(id, name string) error {
	clean, err := store.CleanSiteName(name)
	if err != nil {
		return err
	}
	info, ok := s.infos[id]
	if !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if info.Locked != nil {
		return fmt.Errorf("%w: %s", ext.ErrSiteLocked, id)
	}
	info.Name = clean
	s.infos[id] = info
	return nil
}

// UpdateTags mirrors the real siteService: gone, locked, then the callback,
// then the core's one tag rule; an empty result is stored as nil.
func (s *fakeSites) UpdateTags(id string, edit func([]string) ([]string, error)) error {
	info, ok := s.infos[id]
	if !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if info.Locked != nil {
		return fmt.Errorf("%w: %s", ext.ErrSiteLocked, id)
	}
	next, err := edit(append([]string(nil), info.Tags...))
	if err != nil {
		return err
	}
	clean, err := store.CleanTags(next)
	if err != nil {
		return err
	}
	if len(clean) == 0 {
		clean = nil
	}
	info.Tags = clean
	s.infos[id] = info
	return nil
}

func (s *fakeSites) RotateEditPassword(id string) (string, error) {
	if info, ok := s.infos[id]; ok && info.Locked != nil {
		return "", fmt.Errorf("%w: %s", ext.ErrSiteLocked, id)
	}
	s.rotated = append(s.rotated, id)
	return "freshEditPw123456789012", nil
}

// guardOwner is the owner check the core's *IfOwner writers make under the
// site lock: onGuarded first, then a site that is gone, then the owner.
func (s *fakeSites) guardOwner(id, owner string) error {
	if s.onGuarded != nil {
		s.onGuarded(id)
	}
	i, ok := s.info(id)
	if !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if owner == "" || i.Owner != owner {
		return fmt.Errorf("%w: %s", ext.ErrNotOwner, id)
	}
	return nil
}

func (s *fakeSites) RotateEditPasswordIfOwner(id, owner string) (string, error) {
	if err := s.guardOwner(id, owner); err != nil {
		return "", err
	}
	return s.RotateEditPassword(id)
}

func (s *fakeSites) SetNameIfOwner(id, owner, name string) error {
	if _, err := store.CleanSiteName(name); err != nil {
		return err
	}
	if err := s.guardOwner(id, owner); err != nil {
		return err
	}
	return s.SetName(id, name)
}

func (s *fakeSites) UpdateTagsIfOwner(id, owner string, edit func([]string) ([]string, error)) error {
	if err := s.guardOwner(id, owner); err != nil {
		return err
	}
	return s.UpdateTags(id, edit)
}

// SetLock and ReleaseLock mirror store.SetLock and store.ReleaseLock: an
// account lock never replaces a lock, a replacing lock keeps the lock's date
// and evidence hold, and ReleaseLock lifts only its own kind.
func (s *fakeSites) SetLock(id string, lock *ext.SiteLock) error {
	if err := s.lockErrs[id]; err != nil {
		return err
	}
	info, ok := s.infos[id]
	if !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	switch {
	case lock == nil:
		info.Locked = nil
	case (lock.By == ext.LockByAccount || lock.By == ext.LockByScanner) && info.Locked != nil:
		return nil
	default:
		l := *lock
		l.Hold, l.PurgeAt = nil, nil
		if l.At.IsZero() {
			l.At = time.Now()
		}
		if info.Locked != nil {
			l.At, l.Hold = info.Locked.At, info.Locked.Hold
		}
		if s.retention > 0 {
			at := l.At.Add(s.retention)
			l.PurgeAt = &at
		}
		info.Locked = &l
	}
	s.infos[id] = info
	return nil
}

// SetHold mirrors store.SetHold: only on a locked site, and the first hold
// stays. The retention's end (PurgeAt) does not move.
func (s *fakeSites) SetHold(id string, hold *ext.LockHold) error {
	info, ok := s.infos[id]
	if !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if info.Locked == nil {
		return fmt.Errorf("%w: %s", ext.ErrSiteNotLocked, id)
	}
	l := *info.Locked
	switch {
	case hold == nil:
		l.Hold = nil
	case l.Hold == nil:
		h := *hold
		l.Hold = &h
	}
	info.Locked = &l
	s.infos[id] = info
	s.holds = append(s.holds, id)
	return nil
}

func (s *fakeSites) ReleaseLock(id, by string) (bool, error) {
	if err := s.lockErrs[id]; err != nil {
		return false, err
	}
	info, ok := s.infos[id]
	if !ok {
		return false, fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if info.Locked == nil || info.Locked.By != by {
		return false, nil
	}
	if info.Locked.Hold != nil {
		// a held lock is the operator's own from then on, as the store does
		l := *info.Locked
		l.By = ext.LockByAdmin
		info.Locked = &l
		s.infos[id] = info
		return false, nil
	}
	info.Locked = nil
	s.infos[id] = info
	return true, nil
}

// ClearFindings mirrors the store: the findings go (into the reviewed set).
func (s *fakeSites) ClearFindings(id, shown string) error {
	info, ok := s.infos[id]
	if !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if info.FindingsKey != shown {
		return ext.ErrFindingsChanged
	}
	info.Findings, info.FindingsKey = nil, ""
	s.infos[id] = info
	s.cleared = append(s.cleared, id)
	return nil
}

func (s *fakeSites) Reports() ([]ext.AbuseReport, error) { return s.reports, nil }

// leave is a delete that could not remove everything, when remains says so. As
// in the store, the site keeps the date of its first delete and what ends it,
// and forgets everything else, its admins too.
func (s *fakeSites) leave(id string) error {
	left, ok := s.remains[id]
	info, known := s.infos[id]
	if !ok || !known {
		return nil
	}
	at := time.Now()
	if info.Locked.Deleted() {
		at = info.Locked.At
	}
	s.infos[id] = ext.SiteInfo{
		ViewID: info.ViewID, Owner: info.Owner, Mode: info.Mode, ViewURL: info.ViewURL, EditURL: info.EditURL,
		Bytes: info.Bytes, Files: info.Files, CreatedAt: info.CreatedAt, UpdatedAt: info.UpdatedAt,
		Locked: &ext.SiteLock{At: at, By: ext.LockByDelete, Reason: "not everything could be removed yet: " + left},
	}
	return fmt.Errorf("%w: %s", ext.ErrSiteRemains, left)
}

func (s *fakeSites) ForceDelete(id string) error {
	if _, ok := s.infos[id]; !ok {
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if err := s.leave(id); err != nil {
		return err
	}
	s.forceDeleted = append(s.forceDeleted, id)
	s.deleted = append(s.deleted, id) // a delete like any other, to a test counting them
	delete(s.infos, id)
	return nil
}

func (s *fakeSites) Delete(id string) error {
	if err := s.deleteErrs[id]; err != nil {
		return err
	}
	if info, ok := s.infos[id]; ok && info.Locked.Holds() {
		return fmt.Errorf("%w: %s", ext.ErrSiteLocked, id)
	}
	if err := s.leave(id); err != nil {
		return err
	}
	if _, ok := s.infos[id]; !ok {
		// The real siteService reports a stale reference as ErrSiteGone, and a
		// caller erasing an account has to be able to tell that from a site it
		// could not delete. A fake that quietly succeeded would hide the
		// difference.
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	s.deleted = append(s.deleted, id)
	delete(s.infos, id)
	return nil
}
func (s *fakeSites) ApplyQuota(id string, g ext.CreateGrant) error {
	if err := s.applyErrs[id]; err != nil {
		return err
	}
	info, ok := s.infos[id]
	if !ok {
		// The real siteService looks the site up first and reports a stale
		// reference as ErrSiteGone. A fake that quietly succeeds for ids it has
		// never seen hides the whole dangling-ownership-marker failure mode, so
		// tests must register every site they link.
		return fmt.Errorf("%w: %s", ext.ErrSiteGone, id)
	}
	if info.Locked != nil {
		return nil // the hold freezes a locked site, as the real one does
	}
	if s.quotas == nil {
		s.quotas = map[string]ext.CreateGrant{}
	}
	s.quotas[id] = g
	// Mirror just enough of store.ApplyQuota for Info to reflect the restamp:
	// an uncapped tier lifts a tier expiry, a capped one gives a site that has
	// none the downgrade grace. Without this the fake would report pre-restamp
	// data forever and no test could see a stale render.
	switch {
	case g.MaxExpiryDays <= 0:
		info.ExpiresAt = nil
	case info.ExpiresAt == nil:
		grace := time.Now().Add(30 * 24 * time.Hour)
		info.ExpiresAt = &grace
	}
	s.infos[id] = info
	return nil
}

// site registers a site the fake knows about, which every test that links an id
// to an account must do: ApplyQuota reports an unregistered id as ext.ErrSiteGone.
func (s *fakeSites) site(id string) {
	if _, ok := s.infos[id]; !ok {
		s.infos[id] = ext.SiteInfo{ViewID: id, Mode: "webserver"}
	}
}

type fakeHost struct {
	dir         string
	sites       *fakeSites
	pathViews   bool
	mcpIssuer   string
	gitClientID string
	// publishURL is what PublishURL answers; "" means "/", the default.
	publishURL string
}

func (h *fakeHost) DataDir() string        { return h.dir }
func (h *fakeHost) BaseDomain() string     { return "sitebin.example" }
func (h *fakeHost) HTTPOnly() bool         { return true }
func (h *fakeHost) Secret() []byte         { return []byte("0123456789abcdef0123456789abcdef") }
func (h *fakeHost) PathViews() bool        { return h.pathViews }
func (h *fakeHost) Sites() ext.SiteService { return h.sites }

// LockRetention is the fake SiteService's, so the register's wording and the
// fake's purge dates agree.
func (h *fakeHost) LockRetention() time.Duration { return h.sites.retention }

// mcpIssuer is empty by default: the enterprise suite must keep proving that
// everything works with MCP OAuth switched off, which is how every instance
// starts.
func (h *fakeHost) BaseURL() string          { return "http://sitebin.example" }
func (h *fakeHost) MCPOAuthIssuer() string   { return h.mcpIssuer }
func (h *fakeHost) MCPResource() string      { return "https://sitebin.example/mcp" }
func (h *fakeHost) GitOAuthClientID() string { return h.gitClientID }
func (h *fakeHost) PublishURL() string {
	if h.publishURL == "" {
		return "/"
	}
	return h.publishURL
}

func setupAccounts(t *testing.T) (*provider, *fakeHost, http.Handler) {
	t.Helper()
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	p := newProvider()
	host := &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}
	if err := initT(t, p, host); err != nil {
		t.Fatalf("Init: %v", err)
	}
	mux := http.NewServeMux()
	for pat, h := range p.PublicRoutes() {
		mux.Handle(pat, h)
	}
	return p, host, mux
}

func form(v url.Values) *http.Request {
	r := httptest.NewRequest("POST", "/", strings.NewReader(v.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return r
}

func TestPathViewsRefusedWithAccounts(t *testing.T) {
	t.Setenv("SITEBIN_ACCOUNT_MODE", "accounts")
	p := newProvider()
	host := &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}, pathViews: true}
	err := initT(t, p, host)
	if err == nil || !strings.Contains(err.Error(), "SITEBIN_VIEW_ACCESS") {
		t.Fatalf("expected path+accounts to be refused, got %v", err)
	}
}

func TestCustomDomainsAllowedInEnterprise(t *testing.T) {
	p, _, _ := setupAccounts(t) // enterprise provider
	if err := p.CustomDomainsAllowed(); err != nil {
		t.Error("enterprise should allow custom domains")
	}
}

func TestAuthorizeCreateRequiresLogin(t *testing.T) {
	p, _, _ := setupAccounts(t)
	_, err := p.AuthorizeCreate(httptest.NewRequest("POST", "/api/sites", nil))
	var ce *ext.CreateError
	if !errors.As(err, &ce) || ce.Status != 401 {
		t.Fatalf("expected 401 CreateError, got %v", err)
	}
}

func TestSignupLoginDashboardFlow(t *testing.T) {
	p, host, mux := setupAccounts(t)

	// signup
	req := form(url.Values{"email": {"user@example.com"}, "password": {"password123"}})
	req.URL.Path = "/account/signup"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("signup = %d, want 303 (%s)", w.Code, w.Body)
	}
	cookie := sessionCookie(t, w)

	// authorized creation now returns the account id
	acc, _ := p.accounts.ByEmail("user@example.com")
	authReq := httptest.NewRequest("POST", "/api/sites", nil)
	authReq.AddCookie(cookie)
	grant, err := p.AuthorizeCreate(authReq)
	if err != nil || grant.OwnerAccountID != acc.ID {
		t.Fatalf("AuthorizeCreate after login = %+v, %v", grant, err)
	}

	// give the account a site and confirm the dashboard shows it
	viewID := "abcdefghijklmnopqrstuvwxyz"
	linkOwned(p, acc, viewID)
	host.sites.infos[viewID] = ext.SiteInfo{ViewID: viewID, Mode: "webserver", ViewURL: "http://" + viewID + ".sitebin.example", EditURL: "http://sitebin.example/e/x"}

	dash := httptest.NewRequest("GET", "/account", nil)
	dash.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, dash)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "user@example.com") || !strings.Contains(w.Body.String(), viewID) {
		t.Fatalf("dashboard = %d, body missing account/site", w.Code)
	}

	csrf := p.csrf(acc)

	// rotate edit password
	rot := form(url.Values{"csrf": {csrf}})
	rot.URL.Path = "/account/sites/" + viewID + "/rotate"
	rot.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, rot)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "freshEditPw") {
		t.Fatalf("rotate = %d, body %q", w.Code, w.Body)
	}
	if len(host.sites.rotated) != 1 {
		t.Errorf("rotate not called: %v", host.sites.rotated)
	}

	// rotate without CSRF is forbidden
	badRot := form(url.Values{})
	badRot.URL.Path = "/account/sites/" + viewID + "/rotate"
	badRot.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, badRot)
	if w.Code != http.StatusForbidden {
		t.Fatalf("rotate w/o csrf = %d, want 403", w.Code)
	}

	// delete the site
	del := form(url.Values{"csrf": {csrf}})
	del.URL.Path = "/account/sites/" + viewID + "/delete"
	del.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, del)
	if w.Code != http.StatusSeeOther {
		t.Fatalf("delete site = %d", w.Code)
	}
	if len(host.sites.deleted) != 1 || host.sites.deleted[0] != viewID {
		t.Errorf("site not deleted: %v", host.sites.deleted)
	}
	if p.owns(acc, viewID) {
		t.Error("account still owns deleted site")
	}
}

func TestLoginWrongPasswordRerenders(t *testing.T) {
	p, _, mux := setupAccounts(t)
	p.local.Signup("a@example.com", "password123", "")

	req := form(url.Values{"email": {"a@example.com"}, "password": {"wrong"}})
	req.URL.Path = "/account/login"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Incorrect email or password") {
		t.Fatalf("login fail = %d, body missing error", w.Code)
	}
	if sessionCookieMaybe(w) != nil {
		t.Error("session set on failed login")
	}
}

func TestDeleteAccount(t *testing.T) {
	p, _, mux := setupAccounts(t)
	// signup
	req := form(url.Values{"email": {"z@example.com"}, "password": {"password123"}})
	req.URL.Path = "/account/signup"
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	cookie := sessionCookie(t, w)
	acc, _ := p.accounts.ByEmail("z@example.com")

	// Two steps: /account/delete confirms, /account/delete/confirm deletes.
	del := form(url.Values{"csrf": {p.csrf(acc)}})
	del.URL.Path = "/account/delete"
	del.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, del)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "/account/delete/confirm") {
		t.Fatalf("delete step one = %d", w.Code)
	}
	del = form(url.Values{"csrf": {p.csrf(acc)}})
	del.URL.Path = "/account/delete/confirm"
	del.AddCookie(cookie)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, del)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "Account deleted") {
		t.Fatalf("delete account = %d", w.Code)
	}
	if _, err := p.accounts.ByEmail("z@example.com"); err == nil {
		t.Error("account survived deletion")
	}
}

func sessionCookie(t *testing.T, w *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	c := sessionCookieMaybe(w)
	if c == nil {
		t.Fatal("no session cookie set")
	}
	return c
}

func sessionCookieMaybe(w *httptest.ResponseRecorder) *http.Cookie {
	for _, c := range w.Result().Cookies() {
		if c.Name == "sitebin_s" && c.Value != "" {
			return c
		}
	}
	return nil
}

// The Git endpoint is the second place an OAuth access token acts. Its marker
// opens BearerCredential's verifier exactly as the MCP marker does, and
// nothing else: site creation (accountForAPI) stays /mcp's alone, and an
// unmarked request still never reaches the issuer.
func TestBearerCredentialHonoursGitCaller(t *testing.T) {
	ti := newTestIssuer(t)
	p, _ := setupMCPOAuthInstance(t, ti, nil)
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, testSubject, "agent-owner@example.com", true, "")
	if err != nil {
		t.Fatal(err)
	}
	tok := ti.sign(t, nil, nil)
	gitRequest := func(secret string) *http.Request {
		r := bearerRequest(secret, false)
		return r.WithContext(ext.WithGitCaller(r.Context()))
	}

	if _, ok := p.BearerCredential(bearerRequest(tok, false)); ok {
		t.Fatal("an OAuth token was honoured with no marker")
	}
	if n := ti.discoveries.Load(); n != 0 {
		t.Fatalf("an unmarked request reached the issuer (%d discoveries)", n)
	}
	cred, ok := p.BearerCredential(gitRequest(tok))
	if !ok || cred.AccountID != acc.ID || !cred.OAuth || len(cred.Scopes) == 0 {
		t.Fatalf("BearerCredential with the Git marker = %+v, %v", cred, ok)
	}
	if _, ok := p.accountForAPI(gitRequest(tok)); ok {
		t.Error("accountForAPI honoured an OAuth token on a Git request: Git creates no sites")
	}
	// A suspended account's token is refused on Git as everywhere.
	if err := p.accounts.Update(acc, func(a *account.Account) error { now := time.Now(); a.SuspendedAt = &now; return nil }); err != nil {
		t.Fatal(err)
	}
	if _, ok := p.BearerCredential(gitRequest(tok)); ok {
		t.Error("a suspended account's OAuth token was honoured on a Git request")
	}
}

// Through the provider, a consent refusal on a Git request is noted in the
// request's slot — outstanding when the stack said so, unavailable when it
// could not say — and the token is refused as before. On /mcp, which installs
// no slot, the answer is the same refusal it always was.
func TestBearerCredentialNotesConsentOnGit(t *testing.T) {
	ti := newTestIssuer(t)
	consent := newConsentStack(t)
	p, _ := setupMCPOAuthInstance(t, ti, stackStub(consent))
	if _, err := p.accounts.CreateOAuth(account.OIDCProv, testSubject, "agent-owner@example.com", true, ""); err != nil {
		t.Fatal(err)
	}
	tok := ti.sign(t, nil, nil)
	onGit := func() (bool, ext.Refusal) {
		r := bearerRequest(tok, false)
		ctx := ext.WithRefusalNote(ext.WithGitCaller(r.Context()))
		_, ok := p.BearerCredential(r.WithContext(ctx))
		return ok, ext.RefusalFrom(ctx)
	}
	for _, c := range []struct {
		name   string
		status int
		body   string
		want   ext.Refusal
	}{
		{"outstanding", 200, outstandingBody, ext.RefusalConsent},
		{"stack 500", 500, `{}`, ext.RefusalUnavailable},
	} {
		consent.answer(c.status, c.body)
		ok, why := onGit()
		if ok || why != c.want {
			t.Errorf("%s: honoured=%v noted %v, want refused with %v", c.name, ok, why, c.want)
		}
		if _, ok := p.BearerCredential(bearerRequest(tok, true)); ok {
			t.Errorf("%s: /mcp honoured the token", c.name)
		}
	}
}
