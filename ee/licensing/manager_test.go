//go:build ee

package licensing

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type stubFetcher struct {
	key  string
	ok   bool
	err  error
	hits int
	// sawCurrent records the licence the manager offered as the credential,
	// so a test can assert the renewal actually presents what it holds.
	sawCurrent string
}

func (f *stubFetcher) Fetch(_ context.Context, current string) (string, bool, error) {
	f.hits++
	f.sawCurrent = current
	return f.key, f.ok, f.err
}

func newTestManager(t *testing.T, c *chain, now time.Time) (*Manager, string) {
	t.Helper()
	dir := t.TempDir()
	m := NewManager(dir, c.roots(), AppID, func() time.Time { return now })
	t.Cleanup(m.Stop)
	return m, dir
}

func TestManagerLoadsEnvKey(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	st := m.Load(c.key(t))
	if st.State != StateLicensed || st.Source != "env" {
		t.Fatalf("state=%s source=%s, want licensed/env", st.State, st.Source)
	}
	// The env key is never cached: it is supplied on every start by definition.
	if _, err := os.Stat(filepath.Join(dir, "license", cacheFile)); !errors.Is(err, os.ErrNotExist) {
		t.Error("the env key was written to the cache")
	}
}

// SITEBIN_LICENSE_KEY wins over the cache, which is what makes an air-gapped
// install work.
func TestManagerEnvKeyWinsOverCache(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)

	cached := Key(c.cert(t, AppID, refTime.Add(365*24*time.Hour)),
		c.lic(t, AppID, refTime.Add(24*time.Hour), time.Time{}))
	if err := os.MkdirAll(filepath.Join(dir, "license"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "license", cacheFile), []byte(cached), 0o600); err != nil {
		t.Fatal(err)
	}

	envKey := Key(c.cert(t, AppID, refTime.Add(365*24*time.Hour)),
		c.lic(t, AppID, refTime.Add(500*24*time.Hour), time.Time{}))
	st := m.Load(envKey)
	if st.Source != "env" || !st.ExpiresAt.Equal(refTime.Add(500*24*time.Hour)) {
		t.Fatalf("the cached key won: source=%s expires=%s", st.Source, st.ExpiresAt)
	}

	// With no env key the cached one is used.
	m2, _ := newTestManager(t, c, refTime)
	m2.dir = filepath.Join(dir, "license")
	st = m2.Load("")
	if st.Source != "cache" || !st.ExpiresAt.Equal(refTime.Add(24*time.Hour)) {
		t.Fatalf("the cache was not used: source=%s expires=%s", st.Source, st.ExpiresAt)
	}
}

// The trial marker is written on the first start and never moved afterwards —
// otherwise a restart would reset the 90 days.
func TestTrialMarkerIsWrittenOnceAndKept(t *testing.T) {
	c := newChain(t)
	dir := t.TempDir()
	first := NewManager(dir, c.roots(), AppID, func() time.Time { return refTime })
	st := first.Load("")
	if st.State != StateNone || !st.TrialEndsAt.Equal(refTime.Add(TrialPeriod)) {
		t.Fatalf("first start: %s trial ends %s", st.State, st.TrialEndsAt)
	}

	later := refTime.Add(30 * 24 * time.Hour)
	second := NewManager(dir, c.roots(), AppID, func() time.Time { return later })
	st = second.Load("")
	if !st.TrialEndsAt.Equal(refTime.Add(TrialPeriod)) {
		t.Fatalf("a restart moved the trial end to %s", st.TrialEndsAt)
	}
	if st.Restricted {
		t.Error("restricted inside the trial")
	}

	after := refTime.Add(TrialPeriod + time.Hour)
	third := NewManager(dir, c.roots(), AppID, func() time.Time { return after })
	if st := third.Load(""); !st.Restricted || st.State != StateNone {
		t.Fatalf("past the trial: %s restricted=%v", st.State, st.Restricted)
	}
}

// A build with no roots verifies nothing, which is "none" — never "expired",
// and never a refusal to start.
func TestNoRootsIsNone(t *testing.T) {
	c := newChain(t)
	m := NewManager(t.TempDir(), nil, AppID, func() time.Time { return refTime })
	t.Cleanup(m.Stop)
	st := m.Load(c.key(t))
	if st.State != StateNone {
		t.Fatalf("state = %s, want none", st.State)
	}
	if !errors.Is(st.Err, ErrNoRoots) {
		t.Errorf("err = %v", st.Err)
	}
}

// The point of the fetch: a renewed licence reaches a RUNNING instance and is
// applied without a restart.
func TestRefreshAppliesANewLicenseWithoutRestart(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	if st := m.Load(""); st.State != StateNone {
		t.Fatalf("expected an unlicensed start, got %s", st.State)
	}

	renewed := Key(c.cert(t, AppID, refTime.Add(365*24*time.Hour)),
		c.lic(t, AppID, refTime.Add(300*24*time.Hour), time.Time{}))
	m.Start(&stubFetcher{key: renewed, ok: true})
	<-m.Waitc()

	st := m.Status()
	if st.State != StateLicensed || st.Source != "stack" {
		t.Fatalf("state=%s source=%s, want licensed/stack", st.State, st.Source)
	}
	// And it is cached, so the next start does not need the stack at all.
	b, err := os.ReadFile(filepath.Join(dir, "license", cacheFile))
	if err != nil || string(b) != renewed {
		t.Fatalf("the licence was not cached: %v", err)
	}
}

// A fetch that fails, or returns a key this build cannot verify, must leave the
// current licence exactly where it is. It can never restrict.
func TestRefreshNeverRestrictsOnFailure(t *testing.T) {
	c := newChain(t)
	good := c.key(t)

	for name, f := range map[string]*stubFetcher{
		"network error": {err: errors.New("stack unreachable")},
		"no licence":    {ok: false},
		"unverifiable":  {key: "not.a.valid.key", ok: true},
	} {
		m, _ := newTestManager(t, c, refTime)
		if st := m.Load(good); st.State != StateLicensed {
			t.Fatalf("%s: setup: %s", name, st.State)
		}
		// Start() skips an env-sourced licence, so drive the refresh directly.
		m.refreshOnce(f)
		if st := m.Status(); st.State != StateLicensed || st.Restricted {
			t.Errorf("%s: a bad fetch changed the state to %s (restricted=%v)", name, st.State, st.Restricted)
		}
	}
}

// An operator who pasted a key has said which one to use; nothing collects over
// the top of it.
func TestEnvKeySuppressesFetching(t *testing.T) {
	c := newChain(t)
	m, _ := newTestManager(t, c, refTime)
	m.Load(c.key(t))
	f := &stubFetcher{key: c.key(t), ok: true}
	m.Start(f)
	select {
	case <-m.Waitc():
		t.Fatal("a fetch ran while SITEBIN_LICENSE_KEY was set")
	case <-time.After(50 * time.Millisecond):
	}
	if f.hits != 0 {
		t.Errorf("fetcher was called %d times", f.hits)
	}
}

// A key with a typo in it costs the instance twice: it falls to the unlicensed
// trial arm AND stops collecting renewals forever, because Source is stamped
// "env" before the key is verified. That combination is the likeliest way a
// paying customer ends up restricted, so it has to be loud.
func TestUnverifiableEnvKeySaysItAlsoStopsCollecting(t *testing.T) {
	c := newChain(t)
	m, _ := newTestManager(t, c, refTime)

	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	st := m.Load("not.a.license.key")
	if st.State != StateNone {
		t.Fatalf("an unverifiable key must be %q, not %q", StateNone, st.State)
	}

	f := &stubFetcher{key: c.key(t), ok: true}
	m.Start(f)
	select {
	case <-m.Waitc():
		t.Fatal("a fetch ran while SITEBIN_LICENSE_KEY was set")
	case <-time.After(50 * time.Millisecond):
	}
	if f.hits != 0 {
		t.Errorf("fetcher was called %d times", f.hits)
	}

	log := buf.String()
	if !strings.Contains(log, "level=ERROR") {
		t.Errorf("a bad key that also disables collection must be logged at ERROR, got:\n%s", log)
	}
	// Both halves of the trap have to be in the one message; either alone reads
	// as a smaller problem than it is.
	for _, want := range []string{"SITEBIN_LICENSE_KEY", "UNLICENSED", "NOT collect"} {
		if !strings.Contains(log, want) {
			t.Errorf("the startup log never mentions %q:\n%s", want, log)
		}
	}
}

// ---- cluster binding ----

const (
	clusterA = "aaaaaaaaaaaaaaaaaaaaaaaaaa"
	clusterB = "bbbbbbbbbbbbbbbbbbbbbbbbbb"
)

// boundKey mints a key whose licence names clusterID ("" = unbound).
func boundKey(t *testing.T, c *chain, clusterID string) string {
	t.Helper()
	lic, err := SignLicense(LicensePayload{
		AppID:      AppID,
		Holder:     "ACME GmbH",
		Plan:       "team",
		IssuedAt:   refTime.Add(-24 * time.Hour),
		ExpiresAt:  refTime.Add(30 * 24 * time.Hour),
		GraceUntil: refTime.Add(120 * 24 * time.Hour),
		ClusterID:  clusterID,
	}, c.appPriv)
	if err != nil {
		t.Fatal(err)
	}
	return Key(c.cert(t, AppID, refTime.Add(365*24*time.Hour)), lic)
}

// cachedBoundManager caches a key bound to keyCluster and loads it on a manager
// whose own id is ownCluster.
func cachedBoundManager(t *testing.T, keyCluster, ownCluster string) Status {
	t.Helper()
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	if err := os.MkdirAll(filepath.Join(dir, "license"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "license", cacheFile), []byte(boundKey(t, c, keyCluster)), 0o600); err != nil {
		t.Fatal(err)
	}
	m.SetClusterID(ownCluster)
	return m.Load("")
}

func TestManagerKeyBoundToOwnCluster(t *testing.T) {
	if st := cachedBoundManager(t, clusterA, clusterA); st.State != StateLicensed {
		t.Fatalf("state = %s, want licensed", st.State)
	}
}

func TestManagerKeyBoundToOtherCluster(t *testing.T) {
	st := cachedBoundManager(t, clusterB, clusterA)
	if st.State != StateNone || !errors.Is(st.Err, ErrOtherCluster) || !st.BoundElsewhere {
		t.Fatalf("state=%s err=%v boundElsewhere=%v, want none/ErrOtherCluster/true", st.State, st.Err, st.BoundElsewhere)
	}
	if !strings.Contains(st.Notice(), "bound to another installation") {
		t.Errorf("notice = %q", st.Notice())
	}
}

func TestManagerUnboundKeyUnaffected(t *testing.T) {
	if st := cachedBoundManager(t, "", clusterA); st.State != StateLicensed || st.BoundElsewhere {
		t.Fatalf("state=%s boundElsewhere=%v, want licensed/false", st.State, st.BoundElsewhere)
	}
}

func TestManagerNoClusterIDBoundKey(t *testing.T) {
	st := cachedBoundManager(t, clusterA, "")
	if st.State != StateNone || !st.BoundElsewhere {
		t.Fatalf("state=%s boundElsewhere=%v, want none/true (never expired)", st.State, st.BoundElsewhere)
	}
}

// ---- the refusal marker ----

func markerPath(dir string) string { return filepath.Join(dir, "license", boundMarkerFile) }

// seqFetcher answers each call from a list, repeating the last step.
type seqFetcher struct {
	steps []stubFetcher
	n     int
}

func (f *seqFetcher) Fetch(_ context.Context, _ string) (string, bool, error) {
	s := f.steps[f.n]
	if f.n < len(f.steps)-1 {
		f.n++
	}
	return s.key, s.ok, s.err
}

func TestRefreshBoundElsewhereThenSameKeyClears(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	m.SetClusterID(clusterA)
	key := boundKey(t, c, "")
	if err := os.MkdirAll(filepath.Join(dir, "license"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "license", cacheFile), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := m.Load(""); st.State != StateLicensed {
		t.Fatalf("setup: %s", st.State)
	}

	f := &seqFetcher{steps: []stubFetcher{{err: ErrBoundElsewhere}, {key: key, ok: true}}}
	m.refreshOnce(f)
	st := m.Status()
	if !st.BoundElsewhere || st.State != StateNone {
		t.Fatalf("after refusal: state=%s boundElsewhere=%v, want none/true", st.State, st.BoundElsewhere)
	}
	b, err := os.ReadFile(markerPath(dir))
	if err != nil {
		t.Fatalf("marker not written: %v", err)
	}
	if _, perr := time.Parse(time.RFC3339, strings.TrimSpace(string(b))); perr != nil {
		t.Errorf("marker is not RFC3339: %q", b)
	}

	// The stack now returns the SAME key: any success clears the marker.
	m.refreshOnce(f)
	if st := m.Status(); st.BoundElsewhere || st.State != StateLicensed {
		t.Fatalf("after same key: state=%s boundElsewhere=%v, want licensed/false", st.State, st.BoundElsewhere)
	}
	if _, err := os.Stat(markerPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("marker still exists: %v", err)
	}
}

func TestBoundElsewhereMarkerSurvivesRestart(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	m.SetClusterID(clusterA)
	key := boundKey(t, c, "")
	m.refreshOnce(&seqFetcher{steps: []stubFetcher{{err: ErrBoundElsewhere}}})
	if _, err := os.Stat(markerPath(dir)); err != nil {
		t.Fatalf("marker not written: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "license", cacheFile), []byte(key), 0o600); err != nil {
		t.Fatal(err)
	}

	m2 := NewManager(dir, c.roots(), AppID, func() time.Time { return refTime })
	m2.SetClusterID(clusterA)
	st := m2.Load("")
	if !st.BoundElsewhere || st.State != StateNone {
		t.Fatalf("after restart: state=%s boundElsewhere=%v, want none/true", st.State, st.BoundElsewhere)
	}
}

// The marker must not claim "unlicensed" for a licence bound to the own
// cluster that stays licensed.
func TestMarkerWithOwnBoundKeyStaysLicensed(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	m.SetClusterID(clusterA)
	if err := os.MkdirAll(filepath.Join(dir, "license"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "license", cacheFile), []byte(boundKey(t, c, clusterA)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath(dir), []byte(refTime.Format(time.RFC3339)), 0o600); err != nil {
		t.Fatal(err)
	}
	st := m.Load("")
	if st.State != StateLicensed || st.BoundElsewhere || st.Notice() != "" {
		t.Fatalf("state=%s boundElsewhere=%v notice=%q, want licensed/false/empty", st.State, st.BoundElsewhere, st.Notice())
	}
}

func writeMarker(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(dir, "license"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(markerPath(dir), []byte(refTime.Format(time.RFC3339)), 0o600); err != nil {
		t.Fatal(err)
	}
}

// An operator's explicit key wins: a stale marker must not void it, because
// Start never renews an env key and nothing would clear the marker.
func TestMarkerIgnoredForEnvKey(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	m.SetClusterID(clusterA)
	writeMarker(t, dir)
	st := m.Load(boundKey(t, c, ""))
	if st.State != StateLicensed || st.BoundElsewhere || st.Notice() != "" {
		t.Fatalf("state=%s boundElsewhere=%v notice=%q, want licensed/false/empty", st.State, st.BoundElsewhere, st.Notice())
	}
}

// BoundElsewhere is only reported when it voided a held licence or the key
// itself names another cluster.
func TestMarkerWithoutVerifiedLicenceIsNotBoundElsewhere(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	writeMarker(t, dir)
	st := m.Load("")
	if st.BoundElsewhere || st.State != StateNone || st.Restricted || st.Notice() != "" {
		t.Fatalf("no licence: state=%s boundElsewhere=%v notice=%q", st.State, st.BoundElsewhere, st.Notice())
	}

	m2, dir2 := newTestManager(t, c, refTime)
	writeMarker(t, dir2)
	if err := os.WriteFile(filepath.Join(dir2, "license", cacheFile), []byte("not.a.valid.key"), 0o600); err != nil {
		t.Fatal(err)
	}
	st = m2.Load("")
	if st.BoundElsewhere || st.State != StateNone {
		t.Fatalf("malformed key: state=%s boundElsewhere=%v", st.State, st.BoundElsewhere)
	}
}

// The notice carries the instance's FULL cluster id: the holder copies it into
// the portal, which moves the licence to exactly that installation. With no
// readable id there is nothing to copy, and the sentence ends without it.
func TestNoticeWithoutOwnClusterIDOmitsInstallation(t *testing.T) {
	n := (Status{BoundElsewhere: true}).Notice()
	if !strings.HasSuffix(n, "move the licence to this installation in the account portal.") || strings.Contains(n, "id:") {
		t.Errorf("notice without an id = %q", n)
	}
	n = (Status{BoundElsewhere: true, ClusterID: clusterA}).Notice()
	if !strings.HasSuffix(n, "in the account portal with this installation's id: "+clusterA+".") {
		t.Errorf("notice = %q", n)
	}
	if strings.Contains(n, "…") {
		t.Errorf("the id is shortened: %q", n)
	}
}

// captureLog routes slog into a buffer for the rest of the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return &buf
}

// A SITEBIN_LICENSE_KEY bound to another installation is not a typo: it
// verifies, it is just someone else's. And a key from that variable is never
// renewed, so moving the licence in the portal cannot reach this instance. The
// log must say exactly that, and what to do, not "DID NOT VERIFY".
func TestEnvKeyBoundElsewhereSaysHowToMove(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	m.SetClusterID(clusterA)
	buf := captureLog(t)

	st := m.Load(boundKey(t, c, clusterB))
	if st.State != StateNone || !errors.Is(st.Err, ErrOtherCluster) {
		t.Fatalf("state=%s err=%v, want none/ErrOtherCluster", st.State, st.Err)
	}
	f := &stubFetcher{key: c.key(t), ok: true}
	m.Start(f)
	select {
	case <-m.Waitc():
		t.Fatal("a fetch ran while SITEBIN_LICENSE_KEY was set")
	case <-time.After(50 * time.Millisecond):
	}
	if f.hits != 0 {
		t.Errorf("fetcher was called %d times", f.hits)
	}

	// The text handler quotes the message, doubling a Windows path's backslashes.
	log := strings.ReplaceAll(buf.String(), `\\`, `\`)
	if !strings.Contains(log, "level=ERROR") {
		t.Errorf("not logged at ERROR:\n%s", log)
	}
	for _, want := range []string{
		"SITEBIN_LICENSE_KEY holds a licence bound to another installation",
		"never renewed",
		filepath.Join(dir, "license", cacheFile),
		"unset SITEBIN_LICENSE_KEY",
		"(id " + clusterA + ")",
		"account portal",
	} {
		if !strings.Contains(log, want) {
			t.Errorf("the log never says %q:\n%s", want, log)
		}
	}
	if strings.Contains(log, "DID NOT VERIFY") {
		t.Errorf("a key bound elsewhere is reported as a key that did not verify:\n%s", log)
	}
}

// The refusal says "runs unlicensed" only when it voided the held licence (an
// unbound one). A key bound to THIS installation stays licensed until it
// expires, and the log must say that instead.
func TestRefusalLogSaysUnlicensedOnlyWhenVoided(t *testing.T) {
	cases := []struct {
		name, keyCluster string
		voided           bool
	}{
		{"unbound held key", "", true},
		{"own-bound held key", clusterA, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newChain(t)
			m, dir := newTestManager(t, c, refTime)
			m.SetClusterID(clusterA)
			if err := os.MkdirAll(filepath.Join(dir, "license"), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "license", cacheFile), []byte(boundKey(t, c, tc.keyCluster)), 0o600); err != nil {
				t.Fatal(err)
			}
			m.Load("")
			buf := captureLog(t)

			m.refreshOnce(&stubFetcher{err: ErrBoundElsewhere})

			log, st := buf.String(), m.Status()
			if !strings.Contains(log, "level=ERROR") {
				t.Errorf("not logged at ERROR:\n%s", log)
			}
			if tc.voided {
				if !st.BoundElsewhere || !strings.Contains(log, "runs unlicensed") {
					t.Errorf("boundElsewhere=%v log=%s", st.BoundElsewhere, log)
				}
				return
			}
			if st.State != StateLicensed || st.BoundElsewhere {
				t.Fatalf("an own-bound key was downgraded: state=%s boundElsewhere=%v", st.State, st.BoundElsewhere)
			}
			if strings.Contains(log, "runs unlicensed") {
				t.Errorf("claims unlicensed beside a licence that stays in force:\n%s", log)
			}
			for _, want := range []string{"moved to another installation", "stays valid until it expires"} {
				if !strings.Contains(log, want) {
					t.Errorf("the log never says %q:\n%s", want, log)
				}
			}
		})
	}
}

// The hosted instance's first renewal after the upgrade: it holds an unbound
// key, presents its cluster id, and the stack binds the licence and answers
// with the key re-signed for this cluster. That key must be applied and
// cached, with no refusal marker, and the status licensed with the id.
func TestHostedFirstRenewalAppliesTheBoundKey(t *testing.T) {
	c := newChain(t)
	m, dir := newTestManager(t, c, refTime)
	m.SetClusterID(clusterA)
	cachePath := filepath.Join(dir, "license", cacheFile)
	if err := os.MkdirAll(filepath.Dir(cachePath), 0o700); err != nil {
		t.Fatal(err)
	}
	unbound := boundKey(t, c, "")
	if err := os.WriteFile(cachePath, []byte(unbound), 0o600); err != nil {
		t.Fatal(err)
	}
	if st := m.Load(""); st.State != StateLicensed || st.Source != "cache" {
		t.Fatalf("setup: state=%s source=%s", st.State, st.Source)
	}
	buf := captureLog(t)

	bound := boundKey(t, c, clusterA)
	f := &stubFetcher{key: bound, ok: true}
	m.Start(f)
	<-m.Waitc()

	if f.sawCurrent != unbound {
		t.Errorf("the renewal did not present the held key")
	}
	st := m.Status()
	if st.State != StateLicensed || st.Source != "stack" || st.ClusterID != clusterA || st.BoundElsewhere || st.Restricted {
		t.Fatalf("state=%s source=%s cluster=%q boundElsewhere=%v restricted=%v, want licensed/stack/%s/false/false",
			st.State, st.Source, st.ClusterID, st.BoundElsewhere, st.Restricted, clusterA)
	}
	m.mu.RLock()
	claim := m.snap.License.Lic.ClusterID
	m.mu.RUnlock()
	if claim != clusterA {
		t.Errorf("the applied licence claims %q, want %q", claim, clusterA)
	}
	if b, err := os.ReadFile(cachePath); err != nil || string(b) != bound {
		t.Errorf("license.key was not rewritten with the bound key: %v", err)
	}
	if _, err := os.Stat(markerPath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("a refusal marker exists: %v", err)
	}
	if log := buf.String(); !strings.Contains(log, "applied a license collected from the stack") || !strings.Contains(log, "cluster_id="+clusterA) {
		t.Errorf("log = %s", log)
	}
	// And the next start reads the bound key from the cache.
	m2 := NewManager(dir, c.roots(), AppID, func() time.Time { return refTime })
	m2.SetClusterID(clusterA)
	if st := m2.Load(""); st.State != StateLicensed || st.Source != "cache" {
		t.Errorf("restart: state=%s source=%s", st.State, st.Source)
	}
}

func TestRefreshOtherClusterKeyLogsSpecificWarning(t *testing.T) {
	c := newChain(t)
	m, _ := newTestManager(t, c, refTime)
	m.SetClusterID(clusterA)
	m.Load(boundKey(t, c, clusterA))
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelInfo})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	m.refreshOnce(&stubFetcher{key: boundKey(t, c, clusterB), ok: true})
	if !strings.Contains(buf.String(), "bound to another installation") || strings.Contains(buf.String(), "cannot verify") {
		t.Errorf("log = %s", buf.String())
	}
	if st := m.Status(); st.State != StateLicensed || st.Restricted {
		t.Errorf("current licence not kept: %s", st.State)
	}
}

// countingFetcher counts its fetches from the refresh goroutine, and runs
// onFetch in each.
type countingFetcher struct {
	n       atomic.Int32
	onFetch func()
}

func (f *countingFetcher) Fetch(context.Context, string) (string, bool, error) {
	f.n.Add(1)
	if f.onFetch != nil {
		f.onFetch()
	}
	return "", false, nil
}

// eventually waits up to 30 s for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !cond(); {
		if time.Now().After(deadline) {
			t.Fatalf("not within 30 s: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// A cluster's licence is renewed by the writer of the current epoch alone:
// while the gate answers false a refresh round asks the stack nothing, and
// a skipped round is no attempt (Waitc stays open). The round the gate lets
// through fetches once.
func TestLicenceRefreshSkippedWhileGated(t *testing.T) {
	c := newChain(t)
	m, _ := newTestManager(t, c, refTime)
	m.SetRefresh(5 * time.Millisecond)
	var open atomic.Bool
	var asked atomic.Int32
	m.SetGate(func() bool { asked.Add(1); return open.Load() })
	f := &countingFetcher{onFetch: func() { open.Store(false) }} // open for exactly one round
	m.Load("")
	m.Start(f)

	eventually(t, "three rounds asked the gate", func() bool { return asked.Load() >= 3 })
	if n := f.n.Load(); n != 0 {
		t.Fatalf("%d fetches while the gate answered false", n)
	}
	select {
	case <-m.Waitc():
		t.Fatal("a skipped round counted as a refresh attempt")
	default:
	}
	open.Store(true)
	select {
	case <-m.Waitc():
	case <-time.After(30 * time.Second):
		t.Fatal("no fetch within 30 s of the gate answering true")
	}
	seen := asked.Load()
	eventually(t, "three more rounds asked the gate", func() bool { return asked.Load() >= seen+3 })
	if n := f.n.Load(); n != 1 {
		t.Fatalf("%d fetches, want 1 for the one round the gate let through", n)
	}
}

// A manager nobody gave a gate refreshes on every round, as a single
// instance always has.
func TestLicenceRefreshUngatedByDefault(t *testing.T) {
	c := newChain(t)
	m, _ := newTestManager(t, c, refTime)
	m.SetRefresh(5 * time.Millisecond)
	f := &countingFetcher{}
	m.Load("")
	m.Start(f)
	eventually(t, "three fetches", func() bool { return f.n.Load() >= 3 })
}
