//go:build ee

package ownership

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
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

func followerFixture(t *testing.T) (root string, follower *Store, o Offer, inv Invite) {
	t.Helper()
	root = t.TempDir()
	w, err := New(root)
	if err != nil {
		t.Fatal(err)
	}
	o, err = w.CreateOffer(Offer{Sites: []string{ids.New()}, From: ids.New(), ToEmail: "a@example.test", AcceptBy: time.Now().Add(time.Hour)}, 0)
	if err != nil {
		t.Fatal(err)
	}
	inv, err = w.CreateInvite(Invite{Site: ids.New(), From: ids.New(), ToEmail: "b@example.test"}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.LinkShare(ids.New(), ids.New()); err != nil {
		t.Fatal(err)
	}
	follower, err = NewFollower(root)
	if err != nil {
		t.Fatal(err)
	}
	return root, follower, o, inv
}

var followerWrites = map[string]func(s *Store, o Offer, i Invite) error{
	"CreateOffer": func(s *Store, o Offer, i Invite) error {
		_, err := s.CreateOffer(Offer{Sites: []string{ids.New()}, From: ids.New()}, 0)
		return err
	},
	"UpdateOffer": func(s *Store, o Offer, i Invite) error {
		_, err := s.UpdateOffer(o.ID, func(x *Offer) error { x.State = StateCancelled; return nil })
		return err
	},
	"CreateInvite": func(s *Store, o Offer, i Invite) error {
		_, err := s.CreateInvite(Invite{Site: ids.New(), From: ids.New()}, 0)
		return err
	},
	"UpdateInvite": func(s *Store, o Offer, i Invite) error {
		_, err := s.UpdateInvite(i.ID, func(x *Invite) error { x.State = StateCancelled; return nil })
		return err
	},
	"LinkShare":    func(s *Store, o Offer, i Invite) error { return s.LinkShare(ids.New(), ids.New()) },
	"UnlinkShare":  func(s *Store, o Offer, i Invite) error { return s.UnlinkShare(ids.New(), ids.New()) },
	"RemoveShares": func(s *Store, o Offer, i Invite) error { return s.RemoveShares(ids.New()) },
	"PruneFinal": func(s *Store, o Offer, i Invite) error {
		_, _, err := s.PruneFinal(time.Now().Add(time.Hour))
		return err
	},
}

// notWriting: WithLock takes the lock and writes nothing itself.
var notWriting = []string{
	"DailyCount", "GetInvite", "GetOffer", "InvitesByEmail", "InvitesBySender", "InvitesBySite",
	"Follower", "OffersAcceptedBy", "OffersByEmail", "OffersBySender", "OffersBySite", "OnChange", "OpenInvites", "OpenOffers", "SetFollower",
	"ShareMarkers", "SharedSites", "SharingAccounts", "WithLock",
}

func TestFollowerRefusesEveryWrite(t *testing.T) {
	root, follower, o, inv := followerFixture(t)
	before := storetest.Take(t, root, storetest.Options{})
	names := make([]string, 0, len(followerWrites))
	for n := range followerWrites {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		err := followerWrites[n](follower, o, inv)
		if !errors.Is(err, store.ErrFollower) || !errors.Is(err, ErrFollower) {
			t.Errorf("%s on a follower: want ErrFollower, got %v", n, err)
		}
	}
	if d := storetest.Diff(before, storetest.Take(t, root, storetest.Options{})); len(d) != 0 {
		t.Fatalf("a follower changed the tree: %v", d)
	}
	if got, err := follower.GetOffer(o.ID); err != nil || got.ID != o.ID {
		t.Fatalf("GetOffer: %v", err)
	}
	if open, err := follower.OpenInvites(); err != nil || len(open) != 1 {
		t.Fatalf("OpenInvites: %v %v", open, err)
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
	if open, err := s.OpenOffers(); err != nil || len(open) != 0 {
		t.Fatalf("OpenOffers on an empty follower: %v %v", open, err)
	}
	if _, err := s.SharedSites(ids.New()); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Fatalf("created %d entries", len(es))
	}
}

type marks struct {
	mu sync.Mutex
	n  map[string]int
}

func (m *marks) fn(unit string, _ bool) {
	m.mu.Lock()
	if m.n == nil {
		m.n = map[string]int{}
	}
	m.n[unit]++
	m.mu.Unlock()
}

func (m *marks) take() map[string]int {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := m.n
	m.n = nil
	return out
}

func TestChangesNamed(t *testing.T) {
	s := newStore(t)
	m := &marks{}
	s.OnChange(m.fn)
	expect := func(what string) {
		t.Helper()
		got := m.take()
		if got[units.NameOwnership] == 0 || len(got) != 1 {
			t.Errorf("%s: marks = %v, want only %q", what, got, units.NameOwnership)
		}
	}
	o, err := s.CreateOffer(Offer{Sites: []string{ids.New()}, From: ids.New()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	expect("CreateOffer")
	if _, err := s.UpdateOffer(o.ID, func(x *Offer) error { x.State = StateCancelled; return nil }); err != nil {
		t.Fatal(err)
	}
	expect("UpdateOffer")
	i, err := s.CreateInvite(Invite{Site: ids.New(), From: ids.New()}, 0)
	if err != nil {
		t.Fatal(err)
	}
	expect("CreateInvite")
	if _, err := s.UpdateInvite(i.ID, func(x *Invite) error { x.State = StateCancelled; return nil }); err != nil {
		t.Fatal(err)
	}
	expect("UpdateInvite")
	acc, site := ids.New(), ids.New()
	if err := s.LinkShare(acc, site); err != nil {
		t.Fatal(err)
	}
	expect("LinkShare")
	if err := s.UnlinkShare(acc, site); err != nil {
		t.Fatal(err)
	}
	expect("UnlinkShare")
	if err := s.RemoveShares(acc); err != nil {
		t.Fatal(err)
	}
	expect("RemoveShares")
	if _, _, err := s.PruneFinal(time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	expect("PruneFinal")

	// reads mark nothing
	s.GetOffer(o.ID)
	s.OpenOffers()
	s.SharedSites(acc)
	s.DailyCount(acc, time.Now())
	if got := m.take(); len(got) != 0 {
		t.Errorf("reads marked %v", got)
	}
}

func TestWithLockExcludesWriters(t *testing.T) {
	s := newStore(t)
	m := &marks{}
	s.OnChange(m.fn)
	entered, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- s.WithLock(func() error {
			close(entered)
			<-release
			return nil
		})
	}()
	<-entered
	done := make(chan error, 1)
	go func() {
		_, err := s.CreateOffer(Offer{Sites: []string{ids.New()}, From: ids.New()}, 0)
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("CreateOffer ran while WithLock held the store: %v", err)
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
}

func TestSetFollowerRefusesLaterWrites(t *testing.T) {
	s := newStore(t)
	s.SetFollower(true)
	if !s.Follower() {
		t.Fatal("not a follower")
	}
	if _, err := s.CreateOffer(Offer{Sites: []string{ids.New()}, From: ids.New()}, 0); !errors.Is(err, ErrFollower) {
		t.Fatalf("CreateOffer after SetFollower(true): %v", err)
	}
	s.SetFollower(false)
	if _, err := s.CreateOffer(Offer{Sites: []string{ids.New()}, From: ids.New()}, 0); err != nil {
		t.Fatal(err)
	}
}

// A writer whose offers/ folder is gone has an unknown state, never an empty
// one; only a follower that has replicated nothing yet reads it as empty.
func TestMissingFolderIsAnErrorOnAWriter(t *testing.T) {
	s := newStore(t)
	if err := os.RemoveAll(s.offersDir()); err != nil {
		t.Fatal(err)
	}
	if _, err := s.OpenOffers(); err == nil {
		t.Fatal("a writer's missing offers/ read as no offers")
	}
	s.SetFollower(true)
	if o, err := s.OpenOffers(); err != nil || len(o) != 0 {
		t.Fatalf("follower: %v %v", o, err)
	}
}
