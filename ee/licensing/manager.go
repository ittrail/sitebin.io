//go:build ee

package licensing

import (
	"context"
	"crypto/ed25519"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// DefaultRefresh is how often a running instance re-collects its licence from
// the stack. Daily is plenty: a licence carries dates, so the state it implies
// changes on its own; the fetch only exists so a RENEWED licence reaches a
// running container without a restart or a pasted email.
const DefaultRefresh = 24 * time.Hour

// Fetcher collects the current licence for this instance from the stack. It is
// an interface so the HTTP call is swappable and testable, and because the
// stack endpoint is the one part of this that is not verified offline.
type Fetcher interface {
	// Fetch returns the current licence key, or ok=false when the stack has
	// none for this instance. An error means "we do not know", never "expired".
	//
	// current is the licence this instance already holds, empty if it has
	// none. It is passed because the licence IS the credential: a customer's
	// self-hosted instance is not a registered app and has no API key, so it
	// proves who it is by presenting the signed licence it was issued. An
	// expired one still proves it — a signature does not care about expiry,
	// and expiry is exactly when a renewal needs collecting.
	Fetch(ctx context.Context, current string) (key string, ok bool, err error)
}

// Manager holds the instance's licence: it loads the key, keeps the trial
// marker, refreshes from the stack and hands out the derived Status. It never
// fails startup and never restricts anything on a failure.
type Manager struct {
	mu    sync.RWMutex
	snap  Snapshot
	roots []ed25519.PublicKey
	appID string
	dir   string
	// clusterID is this installation's id; a licence bound to any other id
	// does not count. Set before Load/Start.
	clusterID string
	now       func() time.Time

	refresh  time.Duration
	stopOnce sync.Once
	stopc    chan struct{}
	// fetched is closed after the first refresh attempt completes; tests wait
	// on it instead of sleeping.
	fetched chan struct{}
	once    sync.Once

	// onChange is called after any file the manager writes or removes under
	// license/; it must neither block nor take a lock.
	onChange atomic.Pointer[func()]
	// readOnly: nothing under license/ is written or removed (SetReadOnly).
	readOnly atomic.Bool
	// gate, when set, is asked before every refresh round (SetGate).
	gate atomic.Pointer[func() bool]
}

// SetGate makes every refresh round ask fn first and skip the round while
// it answers false: a cluster's licence is renewed by the writer of the
// current epoch alone, and a writer handing over asks the stack nothing. A
// skipped round fetches nothing and is no attempt (Waitc stays open until a
// round runs). nil removes the gate. Call it before Start.
func (m *Manager) SetGate(fn func() bool) {
	if fn == nil {
		m.gate.Store(nil)
		return
	}
	m.gate.Store(&fn)
}

// Gated reports whether a refresh gate is set (SetGate).
func (m *Manager) Gated() bool { return m.gate.Load() != nil }

// gateShut reports whether the gate holds the refresh now.
func (m *Manager) gateShut() bool {
	p := m.gate.Load()
	return p != nil && !(*p)()
}

// errReadOnly is what a write of a read-only manager answers.
var errReadOnly = errors.New("license: this node is no longer the cluster's writer; license files are left as they are")

// SetReadOnly stops (or allows again) every write and removal under
// license/: a cluster writer that became a follower must not change a
// replicated file. The state in memory still moves; only the files stay.
func (m *Manager) SetReadOnly(on bool) { m.readOnly.Store(on) }

// OnChange sets the observer called after the manager changes a file under
// license/ (the cached key, the trial marker, the bound-elsewhere marker),
// or none with nil. Call it before Load.
func (m *Manager) OnChange(fn func()) {
	if fn == nil {
		m.onChange.Store(nil)
		return
	}
	m.onChange.Store(&fn)
}

func (m *Manager) changed() {
	if p := m.onChange.Load(); p != nil {
		(*p)()
	}
}

// NewManager builds a manager storing its trial marker and licence cache under
// dataDir. now may be nil, meaning time.Now.
func NewManager(dataDir string, roots []ed25519.PublicKey, appID string, now func() time.Time) *Manager {
	if now == nil {
		now = time.Now
	}
	return &Manager{
		roots:   roots,
		appID:   appID,
		dir:     filepath.Join(dataDir, "license"),
		now:     now,
		refresh: DefaultRefresh,
		stopc:   make(chan struct{}),
		fetched: make(chan struct{}),
	}
}

const (
	trialFile = "trial-start"
	cacheFile = "license.key"
	// boundMarkerFile records that the stack refused to renew this
	// installation's licence because it is bound elsewhere. It survives a
	// restart and is removed by any successful renewal.
	boundMarkerFile = "bound-elsewhere"
)

// ErrBoundElsewhere is what a Fetcher returns when the stack refused the
// renewal because the licence is bound to another installation.
var ErrBoundElsewhere = errors.New("license: the stack refused the renewal, the license is bound to another installation")

// Load reads the trial marker and resolves a key, without touching the network.
// envKey (SITEBIN_LICENSE_KEY) WINS when set — that is what makes an air-gapped
// install work — and suppresses the cached copy entirely.
//
// It cannot fail: every problem it meets resolves to the unlicensed or unknown
// state and is logged.
func (m *Manager) Load(envKey string) Status {
	trial := m.trialStart()
	snap := Snapshot{Loaded: true, TrialStart: trial, ClusterID: m.clusterID}

	key, source := strings.TrimSpace(envKey), "env"
	if key == "" {
		if cached, err := m.readCache(); err != nil {
			slog.Warn("license: could not read the cached license", "err", err)
			key, source = "", ""
		} else {
			key, source = cached, "cache"
		}
	}
	if key == "" {
		source = ""
	} else {
		snap.Source, snap.raw = source, key
		lic, err := m.verify(key)
		if err != nil {
			// Reported, never enforced on: an unverifiable key is "none".
			snap.Err = err
		} else {
			snap.License = &lic
		}
	}
	// The refusal marker belongs to stack-collected licences. An operator's
	// explicit SITEBIN_LICENSE_KEY wins: Start never renews it, so a stale
	// marker would otherwise void it for good. The file is left alone.
	if source != "env" {
		snap.BoundElsewhere = m.hasBoundMarker()
	}
	m.mu.Lock()
	m.snap = snap
	m.mu.Unlock()
	return snap.StatusAt(m.now())
}

// Status is the derived state right now. Callers must read it per use rather
// than caching it: the state moves with the clock.
func (m *Manager) Status() Status {
	m.mu.RLock()
	snap := m.snap
	m.mu.RUnlock()
	return snap.StatusAt(m.now())
}

// Start begins periodic collection of the licence from the stack and applies
// what it gets WITHOUT a restart. It returns immediately; the first fetch runs
// on its own goroutine, so a stack that is down or slow cannot delay startup.
//
// It is a no-op when there is no fetcher, and when SITEBIN_LICENSE_KEY supplied
// the key — an operator who pasted a key has said which one to use, and an
// air-gapped install has nothing to ask.
func (m *Manager) Start(f Fetcher) {
	if f == nil {
		return
	}
	m.mu.RLock()
	fromEnv, envErr := m.snap.Source == "env", m.snap.Err
	m.mu.RUnlock()
	if fromEnv {
		// Source is set BEFORE the key is verified, on purpose: an operator who
		// pasted a key has said which one to use, and collecting a different
		// one behind their back would be worse than honouring a bad one.
		//
		// But it means a key with a typo in it costs the instance twice over --
		// it falls to the unlicensed trial arm AND stops collecting renewals
		// forever -- so the two together are said loudly and in one line. This
		// is the likeliest way a paying customer ends up restricted, and the
		// only signal they get is in this log.
		//
		// A key bound to ANOTHER installation did verify; it is just someone
		// else's, or was moved away. Moving it to this installation in the
		// portal cannot help while it comes from this variable, because an env
		// key is never renewed. So that case gets its own line, with the way out.
		if errors.Is(envErr, ErrOtherCluster) {
			id := m.clusterID
			if id == "" {
				id = "unknown: the cluster id could not be read, see the error above"
			}
			slog.Error("license: SITEBIN_LICENSE_KEY holds a licence bound to another installation, and a key from this variable is never renewed, so moving the licence cannot reach this instance. Put the key into "+
				filepath.Join(m.dir, cacheFile)+", unset SITEBIN_LICENSE_KEY, then move the licence to this installation (id "+id+") in the account portal.",
				"cluster_id", m.clusterID, "err", envErr)
			return
		}
		if envErr != nil {
			slog.Error("license: SITEBIN_LICENSE_KEY DID NOT VERIFY, so this instance is running UNLICENSED (a 90-day trial, then no new sites) -- and because the key is set, it will NOT collect a licence from the stack either. Fix or unset SITEBIN_LICENSE_KEY.",
				"err", envErr)
			return
		}
		slog.Info("license: SITEBIN_LICENSE_KEY is set; not collecting from the stack")
		return
	}
	go func() {
		m.refreshOnce(f)
		t := time.NewTicker(m.refresh)
		defer t.Stop()
		for {
			select {
			case <-m.stopc:
				return
			case <-t.C:
				m.refreshOnce(f)
			}
		}
	}()
}

// Stop ends the refresh loop. Used by tests and by a cluster writer that
// became a follower (with SetReadOnly); otherwise the running server keeps
// it for the process lifetime. A refresh already running finishes.
func (m *Manager) Stop() { m.stopOnce.Do(func() { close(m.stopc) }) }

// Waitc is closed once the first refresh attempt has finished. Test helper.
func (m *Manager) Waitc() <-chan struct{} { return m.fetched }

// refreshOnce collects a licence and applies it if — and only if — it verifies.
// A fetch that fails, returns nothing, or returns a key that does not check out
// leaves the current licence exactly where it is. Nothing here can restrict,
// with ONE exception, by design: a 409 refusal (ErrBoundElsewhere) records the
// marker, and the marker voids a held key that is UNBOUND (StatusAt), because
// the stack has just said that licence belongs to another installation. A key
// bound to this installation is never voided by it.
func (m *Manager) refreshOnce(f Fetcher) {
	if m.gateShut() {
		slog.Debug("license: the refresh is skipped while this node is not the cluster's writer")
		return
	}
	defer m.once.Do(func() { close(m.fetched) })

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	m.mu.RLock()
	current := m.snap.raw
	m.mu.RUnlock()

	key, ok, err := f.Fetch(ctx, current)
	if errors.Is(err, ErrBoundElsewhere) {
		// The stack bound this licence to another installation. Remember it
		// (also across restarts) so the instance says so. This is the one
		// place a refresh restricts, by design: StatusAt lets the marker void a
		// held UNBOUND key (the instance falls to its trial arm). A key bound
		// to this cluster is left in force until it expires.
		if werr := m.write(boundMarkerFile, []byte(m.now().Format(time.RFC3339))); werr != nil {
			slog.Warn("license: could not record the refusal", "err", werr)
		}
		m.mu.Lock()
		m.snap.BoundElsewhere = true
		m.mu.Unlock()
		if st := m.Status(); st.BoundElsewhere {
			slog.Error("license: the stack refused to renew this license because it is bound to another installation; this instance runs unlicensed",
				st.LogArgs()...)
		} else {
			slog.Error("license: the stack refused to renew this license: it was moved to another installation. The key this instance holds stays valid until it expires",
				st.LogArgs()...)
		}
		return
	}
	if err != nil {
		slog.Warn("license: could not collect the license from the stack; keeping the current one", "err", err)
		return
	}
	if !ok || strings.TrimSpace(key) == "" {
		return
	}
	key = strings.TrimSpace(key)

	m.mu.RLock()
	same := m.snap.raw == key
	m.mu.RUnlock()

	lic, verr := m.verify(key)
	if verr == nil || same {
		// Any successful renewal, the same key included, lifts the marker.
		m.clearBoundMarker()
	}
	if same {
		return
	}
	if errors.Is(verr, ErrOtherCluster) {
		slog.Warn("license: the stack returned a license bound to another installation; keeping the current one", "err", verr)
		return
	}
	if verr != nil {
		slog.Warn("license: the stack returned a license this build cannot verify; keeping the current one", "err", verr)
		return
	}
	if err := m.writeCache(key); err != nil {
		// A cache we could not write costs a fetch on the next start, nothing
		// more. The licence still applies to the running process.
		slog.Warn("license: could not cache the license", "err", err)
	}
	m.mu.Lock()
	m.snap.License = &lic
	m.snap.Err = nil
	m.snap.BoundElsewhere = false
	m.snap.Source = "stack"
	m.snap.raw = key
	m.mu.Unlock()
	slog.Info("license: applied a license collected from the stack",
		m.Status().LogArgs()...)
}

// ---- on-disk state ----

// trialStart returns when this instance first ran, writing the marker on the
// first start. A zero return means "we could not tell", which keeps the trial
// UNKNOWN rather than elapsed — nothing is restricted on it.
func (m *Manager) trialStart() time.Time {
	path := filepath.Join(m.dir, trialFile)
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		t, perr := time.Parse(time.RFC3339, strings.TrimSpace(string(b)))
		if perr != nil {
			slog.Warn("license: trial marker is unreadable; treating the trial as unknown", "path", path, "err", perr)
			return time.Time{}
		}
		return t
	case !errors.Is(err, fs.ErrNotExist):
		slog.Warn("license: could not read the trial marker; treating the trial as unknown", "path", path, "err", err)
		return time.Time{}
	}
	now := m.now()
	if err := m.write(trialFile, []byte(now.Format(time.RFC3339))); err != nil {
		slog.Warn("license: could not write the trial marker; treating the trial as unknown", "path", path, "err", err)
		return time.Time{}
	}
	return now
}

func (m *Manager) hasBoundMarker() bool {
	_, err := os.Stat(filepath.Join(m.dir, boundMarkerFile))
	return err == nil
}

// clearBoundMarker removes the refusal marker and the flag; called on any
// successful renewal.
func (m *Manager) clearBoundMarker() {
	// A read-only manager leaves the file; the flag in memory still lifts.
	if !m.readOnly.Load() {
		err := os.Remove(filepath.Join(m.dir, boundMarkerFile))
		if err == nil {
			m.changed()
		} else if !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("license: could not remove the bound-elsewhere marker", "err", err)
		}
	}
	m.mu.Lock()
	m.snap.BoundElsewhere = false
	m.mu.Unlock()
}

func (m *Manager) readCache() (string, error) {
	b, err := os.ReadFile(filepath.Join(m.dir, cacheFile))
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}

func (m *Manager) writeCache(key string) error { return m.write(cacheFile, []byte(key)) }

func (m *Manager) write(name string, data []byte) error {
	if m.readOnly.Load() {
		return errReadOnly
	}
	if err := os.MkdirAll(m.dir, 0o700); err != nil {
		return err
	}
	tmp := filepath.Join(m.dir, name+".tmp")
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	err := os.Rename(tmp, filepath.Join(m.dir, name))
	m.changed()
	return err
}

// ErrOtherCluster is returned for a key that verifies but is bound to a
// different installation. Callers can tell "someone else's licence" from "a
// broken one"; both end in StateNone, never StateExpired.
var ErrOtherCluster = errors.New("license: bound to another installation")

// SetClusterID sets this installation's cluster id. Must be called before Load
// or Start, like SetRefresh.
func (m *Manager) SetClusterID(id string) { m.clusterID = id }

// verify is Verify plus the binding check; every verification in the manager
// goes through it. An unbound licence passes anywhere; a bound one passes only
// on its own cluster, so an instance with no id accepts no bound key.
func (m *Manager) verify(key string) (License, error) {
	lic, err := Verify(key, m.roots, m.appID, m.now())
	if err != nil {
		return License{}, err
	}
	if id := lic.Lic.ClusterID; id != "" && id != m.clusterID {
		return License{}, ErrOtherCluster
	}
	return lic, nil
}

// SetRefresh overrides how often the licence is re-collected. It exists so
// renewal-in-place can actually be exercised: at a day's interval the only way
// to test it on a real build is to wait a day or ship a modified binary, and a
// path nobody can test is a path nobody knows is broken. Must be called before
// Start.
func (m *Manager) SetRefresh(d time.Duration) {
	if d > 0 {
		m.refresh = d
	}
}
