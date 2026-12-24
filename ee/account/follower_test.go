//go:build ee

package account

import (
	"errors"
	"os"
	"reflect"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// followerFixture is a root a writer filled (two accounts, a site marker, a
// token, billing, tags, provenance) and a follower store over the same root.
func followerFixture(t *testing.T) (root string, follower *Store, a *Account, tok Token) {
	t.Helper()
	root = t.TempDir()
	w, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	a, err = w.CreateLocal("alice@example.test", "hash", "free")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.LinkSite(a, ids.New()); err != nil {
		t.Fatal(err)
	}
	if err := w.LinkBilling(a, "stripe", "cus_1"); err != nil {
		t.Fatal(err)
	}
	tok, _, err = w.CreateToken(a, "ci")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.UpdateTags(a.ID, func(r *TagRegistry) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := w.RecordProvenance(a.ID, provenance.Entry{Time: time.Now(), Action: "x"}); err != nil {
		t.Fatal(err)
	}
	follower, err = NewFollower(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, follower, a, tok
}

// followerWrites is every exported writing method.
var followerWrites = map[string]func(s *Store, a *Account, tok Token) error{
	"CreateLocal": func(s *Store, a *Account, _ Token) error {
		_, err := s.CreateLocal("new@example.test", "h", "free")
		return err
	},
	"CreateOAuth": func(s *Store, a *Account, _ Token) error {
		_, err := s.CreateOAuth(OIDCProv, "sub-x", "x@example.test", true, "free")
		return err
	},
	"Update": func(s *Store, a *Account, _ Token) error {
		return s.Update(a, func(c *Account) error { c.Tier = "pro"; return nil })
	},
	"RefreshEmail": func(s *Store, a *Account, _ Token) error {
		return s.RefreshEmail(a, "moved@example.test", true)
	},
	"LinkSite":    func(s *Store, a *Account, _ Token) error { return s.LinkSite(a, ids.New()) },
	"UnlinkSite":  func(s *Store, a *Account, _ Token) error { return s.UnlinkSite(a, ids.New()) },
	"LinkBilling": func(s *Store, a *Account, _ Token) error { return s.LinkBilling(a, "stripe", "cus_2") },
	"CreateToken": func(s *Store, a *Account, _ Token) error {
		_, _, err := s.CreateToken(a, "n")
		return err
	},
	"DeleteToken": func(s *Store, a *Account, tok Token) error { return s.DeleteToken(a, tok.ID) },
	"UpdateTags": func(s *Store, a *Account, _ Token) error {
		return s.UpdateTags(a.ID, func(r *TagRegistry) error { return nil })
	},
	"RecordProvenance": func(s *Store, a *Account, _ Token) error {
		return s.RecordProvenance(a.ID, provenance.Entry{Time: time.Now(), Action: "y"})
	},
	"PurgeProvenance": func(s *Store, a *Account, _ Token) error {
		_, err := s.PurgeProvenance(a.ID, time.Now().Add(time.Hour))
		return err
	},
	"Delete": func(s *Store, a *Account, _ Token) error { return s.Delete(a, nil) },
}

// notWriting are the exported *Store methods that write nothing. WithLock
// takes the lock and writes nothing itself; it is for the applier.
var notWriting = []string{
	"ByBilling", "ByEmail", "ByID", "ByOAuth", "ByToken", "ListIDs", "ListSiteIDs", "ListTokens",
	"Follower", "OnChange", "Provenance", "SetFollower", "SiteMarkers", "Tags", "WithLock",
}

func TestFollowerRefusesEveryWrite(t *testing.T) {
	root, follower, a, tok := followerFixture(t)
	before := storetest.Take(t, root, storetest.Options{})
	names := make([]string, 0, len(followerWrites))
	for n := range followerWrites {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		err := followerWrites[n](follower, a, tok)
		if !errors.Is(err, store.ErrFollower) || !errors.Is(err, ErrFollower) {
			t.Errorf("%s on a follower: want ErrFollower, got %v", n, err)
		}
	}
	if d := storetest.Diff(before, storetest.Take(t, root, storetest.Options{})); len(d) != 0 {
		t.Fatalf("a follower changed the tree: %v", d)
	}
	// reads work
	if got, err := follower.ByID(a.ID); err != nil || got.Email != a.Email {
		t.Fatalf("ByID: %v", err)
	}
	if got, ok := follower.ByToken("sbp_nonsense"); ok || got != nil {
		t.Fatal("ByToken accepted a bad token")
	}
	if toks, err := follower.ListTokens(a); err != nil || len(toks) != 1 {
		t.Fatalf("ListTokens: %v %v", toks, err)
	}
	if _, err := follower.Provenance(a.ID); err != nil {
		t.Fatal(err)
	}
}

func TestFollowerTableCoversEveryMethod(t *testing.T) {
	classified := map[string]bool{}
	for n := range followerWrites {
		classified[n] = true
	}
	for _, n := range notWriting {
		classified[n] = true
	}
	typ := reflect.TypeOf(&Store{})
	seen := map[string]bool{}
	for i := 0; i < typ.NumMethod(); i++ {
		name := typ.Method(i).Name
		seen[name] = true
		if !classified[name] {
			t.Errorf("classify %s: does it write?", name)
		}
	}
	for n := range classified {
		if !seen[n] {
			t.Errorf("%s is classified but is not an exported *Store method", n)
		}
	}
}

func TestNewFollowerCreatesNothing(t *testing.T) {
	dir := t.TempDir()
	s, err := NewFollower(dir)
	if err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("NewFollower created %d entries", len(es))
	}
	if ids, err := s.ListIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("ListIDs on an empty follower: %v %v", ids, err)
	}
	if _, err := s.ByID(ids.New()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ByID: %v", err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("reads created %d entries", len(es))
	}
}

// marks collects what an observer is told. It takes no store lock.
type marks struct {
	mu   sync.Mutex
	seen []string
}

func (m *marks) fn(unit string, _ bool) {
	m.mu.Lock()
	m.seen = append(m.seen, unit)
	m.mu.Unlock()
}

func (m *marks) take() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]int{}
	for _, u := range m.seen {
		out[u]++
	}
	m.seen = nil
	return out
}

func wantMarks(t *testing.T, what string, got map[string]int, want ...string) {
	t.Helper()
	for _, w := range want {
		if got[w] == 0 {
			t.Errorf("%s: no mark for %s (got %v)", what, w, got)
		}
	}
}

func TestChangesNamed(t *testing.T) {
	s := newStore(t)
	m := &marks{}
	s.OnChange(m.fn)

	a, err := s.CreateLocal("alice@example.test", "h", "free")
	if err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "CreateLocal", m.take(), units.AccountName(a.ID), units.AccountIndexName("email", hashKey("alice@example.test")))

	b, err := s.CreateOAuth(OIDCProv, "sub-b", "bob@example.test", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "CreateOAuth", m.take(), units.AccountName(b.ID),
		units.AccountIndexName("oauth", hashKey(string(OIDCProv)+":sub-b")),
		units.AccountIndexName("email", hashKey("bob@example.test")))

	site := ids.New()
	if err := s.LinkSite(a, site); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "LinkSite", m.take(), units.AccountName(a.ID))

	if err := s.UnlinkSite(a, site); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "UnlinkSite", m.take(), units.AccountName(a.ID))

	if err := s.LinkBilling(a, "stripe", "cus_9"); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "LinkBilling", m.take(), units.AccountIndexName("billing", hashKey("stripe:cus_9")))

	tok, secret, err := s.CreateToken(a, "ci")
	if err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "CreateToken", m.take(), units.AccountName(a.ID), units.AccountIndexName("token", hashKey(secret)))

	if err := s.DeleteToken(a, tok.ID); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "DeleteToken", m.take(), units.AccountName(a.ID), units.AccountIndexName("token", hashKey(secret)))

	if err := s.UpdateTags(a.ID, func(r *TagRegistry) error { return nil }); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "UpdateTags", m.take(), units.AccountName(a.ID))

	if err := s.RecordProvenance(a.ID, provenance.Entry{Time: time.Now(), Action: "x"}); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "RecordProvenance", m.take(), units.AccountName(a.ID))

	if _, err := s.PurgeProvenance(a.ID, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "PurgeProvenance", m.take(), units.AccountName(a.ID))

	if err := s.Update(a, func(c *Account) error { c.Tier = "pro"; return nil }); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "Update", m.take(), units.AccountName(a.ID))

	// reads mark nothing
	s.ByID(a.ID)
	s.ListTokens(a)
	s.Tags(a.ID)
	s.Provenance(a.ID)
	if got := m.take(); len(got) != 0 {
		t.Errorf("reads marked %v", got)
	}

	if err := s.Update(a, func(c *Account) error {
		c.Billing = &Billing{Provider: "stripe", Customer: "cus_9"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	m.take()
	if err := s.Delete(a, nil); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "Delete", m.take(), units.AccountName(a.ID),
		units.AccountIndexName("email", hashKey("alice@example.test")),
		units.AccountIndexName("billing", hashKey("stripe:cus_9")))
}

func TestDeleteMarksTheTokenIndex(t *testing.T) {
	s := newStore(t)
	a, err := s.CreateLocal("t@example.test", "h", "free")
	if err != nil {
		t.Fatal(err)
	}
	_, secret, err := s.CreateToken(a, "ci")
	if err != nil {
		t.Fatal(err)
	}
	m := &marks{}
	s.OnChange(m.fn)
	if err := s.Delete(a, nil); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "Delete", m.take(), units.AccountIndexName("token", hashKey(secret)))
}

func TestWithLockExcludesWriters(t *testing.T) {
	s := newStore(t)
	a, err := s.CreateLocal("l@example.test", "h", "free")
	if err != nil {
		t.Fatal(err)
	}
	m := &marks{}
	s.OnChange(m.fn)

	entered, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- s.WithLock(a.ID, func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	done := make(chan error, 1)
	go func() {
		done <- s.Update(a, func(c *Account) error { c.Tier = "pro"; return nil })
	}()
	select {
	case err := <-done:
		t.Fatalf("Update ran while WithLock held the account: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	if got := m.take(); len(got) != 0 {
		t.Fatalf("WithLock marked %v", got)
	}
	close(release)
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "Update", m.take(), units.AccountName(a.ID))
}

func TestWithLockOnAFollowerRunsAndMarksNothing(t *testing.T) {
	_, follower, a, _ := followerFixture(t)
	m := &marks{}
	follower.OnChange(m.fn)
	ran := false
	if err := follower.WithLock(a.ID, func() error { ran = true; return nil }); err != nil || !ran {
		t.Fatalf("WithLock: ran=%v err=%v", ran, err)
	}
	if got := m.take(); len(got) != 0 {
		t.Fatalf("marked %v", got)
	}
}

func TestSetFollowerRefusesLaterWrites(t *testing.T) {
	s := newStore(t)
	a, err := s.CreateLocal("sf@example.test", "h", "free")
	if err != nil {
		t.Fatal(err)
	}
	s.SetFollower(true)
	if !s.Follower() {
		t.Fatal("not a follower")
	}
	if err := s.Update(a, func(c *Account) error { c.Tier = "pro"; return nil }); !errors.Is(err, ErrFollower) {
		t.Fatalf("Update after SetFollower(true): %v", err)
	}
	s.SetFollower(false)
	if err := s.Update(a, func(c *Account) error { c.Tier = "pro"; return nil }); err != nil {
		t.Fatal(err)
	}
}

func TestMissingFolderIsAnErrorOnAWriter(t *testing.T) {
	dir := t.TempDir()
	s, err := New(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(s.accountsDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ListIDs(); err == nil {
		t.Fatal("a writer's missing accounts/ read as no accounts")
	}
	s.SetFollower(true)
	if ids, err := s.ListIDs(); err != nil || len(ids) != 0 {
		t.Fatalf("follower: %v %v", ids, err)
	}
}

func TestWithLockRefusesABadID(t *testing.T) {
	s := newStore(t)
	ran := false
	if err := s.WithLock("../x", func() error { ran = true; return nil }); err == nil || ran {
		t.Fatalf("WithLock accepted a bad id: ran=%v err=%v", ran, err)
	}
	s.mu.Lock()
	n := len(s.locks)
	s.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d lock entries for a bad id", n)
	}
}

func TestChangesNamedOnRefreshEmail(t *testing.T) {
	s := newStore(t)
	b, err := s.CreateOAuth(OIDCProv, "sub-move", "from@example.test", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	m := &marks{}
	s.OnChange(m.fn)
	if err := s.RefreshEmail(b, "to@example.test", true); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "RefreshEmail", m.take(), units.AccountName(b.ID),
		units.AccountIndexName("email", hashKey("from@example.test")),
		units.AccountIndexName("email", hashKey("to@example.test")))
}

func TestChangesNamedOnOAuthDelete(t *testing.T) {
	s := newStore(t)
	b, err := s.CreateOAuth(OIDCProv, "sub-del", "del@example.test", true, "free")
	if err != nil {
		t.Fatal(err)
	}
	m := &marks{}
	s.OnChange(m.fn)
	if err := s.Delete(b, nil); err != nil {
		t.Fatal(err)
	}
	wantMarks(t, "Delete", m.take(), units.AccountName(b.ID),
		units.AccountIndexName("oauth", hashKey(string(OIDCProv)+":sub-del")),
		units.AccountIndexName("email", hashKey("del@example.test")))
}
