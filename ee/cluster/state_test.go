//go:build ee

package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	idC = strings.Repeat("c", 26)
	idW = strings.Repeat("a", 26)
	idF = strings.Repeat("b", 26)
	idX = strings.Repeat("d", 26)
	fpW = "sha256:" + strings.Repeat("1", 64)
	fpF = "sha256:" + strings.Repeat("2", 64)
	fpX = "sha256:" + strings.Repeat("3", 64)
	t0  = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)
)

func goodState() State {
	return State{
		Format: 1, ClusterID: idC, Epoch: 2, Revision: 5, Writer: idW,
		Nodes: []NodeEntry{
			{ID: idW, Name: "node-a", Address: "127.0.0.1:7443", Serving: true, Fingerprint: fpW, JoinedAt: t0},
			{ID: idF, Name: "node-b", Fingerprint: fpF, JoinedAt: t0},
		},
		UpdatedAt: t0,
	}
}

func TestStateValidate(t *testing.T) {
	cases := []struct {
		name string
		mod  func(*State)
		ok   bool
	}{
		{"valid", func(*State) {}, true},
		{"format", func(s *State) { s.Format = 2 }, false},
		{"cluster id", func(s *State) { s.ClusterID = "short" }, false},
		{"epoch zero", func(s *State) { s.Epoch = 0 }, false},
		// The bound leaves room for a resume's epoch + 2.
		{"epoch just below the bound", func(s *State) { s.Epoch = 1<<62 - 3 }, true},
		{"epoch + 2 at the bound", func(s *State) { s.Epoch = 1<<62 - 2 }, false},
		{"epoch + 1 at the bound", func(s *State) { s.Epoch = 1<<62 - 1 }, false},
		{"epoch at the bound", func(s *State) { s.Epoch = 1 << 62 }, false},
		{"epoch + 2 wraps", func(s *State) { s.Epoch = ^uint64(0) - 1 }, false},
		{"epoch maximal", func(s *State) { s.Epoch = ^uint64(0) }, false},
		{"writer not listed", func(s *State) { s.Writer = idX }, false},
		{"node id", func(s *State) { s.Nodes[1].ID = "bad" }, false},
		{"node name", func(s *State) { s.Nodes[1].Name = "Bad_Name" }, false},
		{"fingerprint", func(s *State) { s.Nodes[1].Fingerprint = "sha256:zz" }, false},
		{"address", func(s *State) { s.Nodes[1].Address = "http://x:1" }, false},
		{"dup id", func(s *State) { s.Nodes[1].ID = idW }, false},
		{"dup name", func(s *State) { s.Nodes[1].Name = "node-a" }, false},
		{"dup fingerprint", func(s *State) { s.Nodes[1].Fingerprint = fpW }, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := goodState()
			c.mod(&s)
			if err := s.Validate(); (err == nil) != c.ok {
				t.Fatalf("Validate = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestValidNameAndAddress(t *testing.T) {
	for _, n := range []string{"a", "node-1", "a1", strings.Repeat("a", 63)} {
		if ValidName(n) != nil {
			t.Errorf("name %q should be valid", n)
		}
	}
	for _, n := range []string{"", "-a", "a-", "A", "a_b", "a.b", strings.Repeat("a", 64)} {
		if ValidName(n) == nil {
			t.Errorf("name %q should be invalid", n)
		}
	}
	for _, a := range []string{"127.0.0.1:7443", "host.example:1", "[::1]:65535", "[2001:db8::1]:7443", "a-b.example.com:443", "LocalHost:80"} {
		if err := ValidAddress(a); err != nil {
			t.Errorf("address %q: %v", a, err)
		}
	}
	for _, a := range []string{"", "host", ":7443", "host:0", "host:65536", "host:x", "a b:1", "http://h:1", "h:01",
		"user@host:1", "host\x00:1", "host\n:1", "h/x:1", "::1:80", "[::1:80", "[host]:1", "[::1%eth0]:1",
		"[127.0.0.1]:1", "[]:1", "h_x:1", "h:1:2", "héllo:1"} {
		err := ValidAddress(a)
		if err == nil {
			t.Errorf("address %q should be invalid", a)
		} else if len(a) > 6 && strings.Contains(err.Error(), a) {
			t.Errorf("the error repeats the input %q", a)
		}
	}
}

func TestAdopt(t *testing.T) {
	local := goodState()
	bump := func(f func(*State)) State {
		r := goodState()
		f(&r)
		return r
	}
	cases := []struct {
		name   string
		remote State
		from   string
		want   bool
		err    error
	}{
		{"invalid remote", bump(func(s *State) { s.Epoch = 0 }), idW, false, errAny},
		{"foreign cluster", bump(func(s *State) { s.ClusterID = strings.Repeat("e", 26) }), idW, false, ErrForeignCluster},
		{"higher epoch from a member", bump(func(s *State) { s.Epoch = 3; s.Revision = 1 }), idF, true, nil},
		{"lower epoch", bump(func(s *State) { s.Epoch = 1; s.Revision = 99 }), idW, false, nil},
		{"same epoch other writer", bump(func(s *State) { s.Writer = idF }), idF, false, ErrSplitWriter},
		{"same epoch not from writer", bump(func(s *State) { s.Revision = 9 }), idF, false, nil},
		{"same epoch higher revision", bump(func(s *State) { s.Revision = 6 }), idW, true, nil},
		{"same epoch same revision", goodState(), idW, false, nil},
		{"same epoch lower revision", bump(func(s *State) { s.Revision = 4 }), idW, false, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Adopt(local, c.remote, c.from)
			if got != c.want {
				t.Fatalf("adopt = %v, want %v (err %v)", got, c.want, err)
			}
			switch {
			case c.err == nil && err != nil, c.err != nil && err == nil:
				t.Fatalf("err = %v, want %v", err, c.err)
			case c.err != nil && c.err != errAny && !errors.Is(err, c.err):
				t.Fatalf("err = %v, want %v", err, c.err)
			}
		})
	}
}

var errAny = errors.New("any")

func seed(t *testing.T, dir string, st State) {
	t.Helper()
	b, err := encodeState(st)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeDurable(filepath.Join(dir, filepath.FromSlash(StateFile)), b); err != nil {
		t.Fatal(err)
	}
}

func readBytes(t *testing.T, dir string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(StateFile)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newStore(dir string) *StateStore {
	s := NewStateStore(dir)
	s.Now = func() time.Time { return t0.Add(time.Hour) }
	return s
}

func TestStateStoreUpdate(t *testing.T) {
	dir := t.TempDir()
	st := goodState()
	st.Revision = 1
	seed(t, dir, st)
	s := newStore(dir)

	got, err := s.Update(idW, func(s *State) error { s.Nodes[0].Version = "v1"; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got.Revision != 2 || !got.UpdatedAt.Equal(t0.Add(time.Hour)) {
		t.Fatalf("got revision %d at %v", got.Revision, got.UpdatedAt)
	}
	disk, err := s.Current()
	if err != nil || !reflect.DeepEqual(disk, got) {
		t.Fatalf("disk %+v (%v) != returned %+v", disk, err, got)
	}

	before := readBytes(t, dir)
	if _, err := s.Update(idF, func(*State) error { return nil }); !errors.Is(err, ErrNotWriter) {
		t.Fatalf("follower: %v", err)
	}
	boom := errors.New("boom")
	if _, err := s.Update(idW, func(s *State) error { s.Epoch = 9; return boom }); !errors.Is(err, boom) {
		t.Fatalf("fn error: %v", err)
	}
	if _, err := s.Update(idW, func(s *State) error { s.Writer = idX; return nil }); err == nil {
		t.Fatal("an invalid result must be refused")
	}
	if string(readBytes(t, dir)) != string(before) {
		t.Fatal("file changed on a refused update")
	}
}

// From `holding` on, a switchover freezes the writer's state: every
// Update, the join's included, is refused before its change is made.
func TestUpdateRefusedDuringAHandover(t *testing.T) {
	dir := t.TempDir()
	st := goodState()
	st.Revision = 1
	seed(t, dir, st)
	s := newStore(dir)
	if err := writeMarker(dir, HandoverFile, map[string]string{"step": "holding"}); err != nil {
		t.Fatal(err)
	}
	before := readBytes(t, dir)
	ran := false
	if _, err := s.Update(idW, func(*State) error { ran = true; return nil }); !errors.Is(err, ErrHandover) {
		t.Fatalf("update during a handover: %v", err)
	}
	if ran {
		t.Fatal("the change ran during a handover")
	}
	if string(readBytes(t, dir)) != string(before) {
		t.Fatal("the state changed during a handover")
	}

	// A handover marker that cannot be checked refuses too: unknown is not
	// "no switchover".
	boom := errors.New("i/o error")
	s.stat = func(p string) (os.FileInfo, error) {
		if p == abs(dir, HandoverFile) {
			return nil, boom
		}
		return os.Stat(p)
	}
	if err := os.Remove(abs(dir, HandoverFile)); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(idW, func(*State) error { ran = true; return nil }); !errors.Is(err, boom) || ran {
		t.Fatalf("update with an unreadable handover marker: %v (ran %v)", err, ran)
	}
	if string(readBytes(t, dir)) != string(before) {
		t.Fatal("the state changed although the handover marker could not be checked")
	}

	s.stat = os.Stat
	got, err := s.Update(idW, func(*State) error { ran = true; return nil })
	if err != nil || !ran || got.Revision != 2 {
		t.Fatalf("update after the handover: %+v, %v (ran %v)", got, err, ran)
	}
}

func TestStateStoreConcurrentUpdates(t *testing.T) {
	dir := t.TempDir()
	st := goodState()
	st.Revision = 1
	seed(t, dir, st)
	a, b := newStore(dir), newStore(dir)
	var wg sync.WaitGroup
	errs := make(chan error, 40)
	for _, s := range []*StateStore{a, b} {
		for i := 0; i < 20; i++ {
			wg.Add(1)
			go func(s *StateStore) {
				defer wg.Done()
				_, err := s.Update(idW, func(*State) error { return nil })
				errs <- err
			}(s)
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	got, err := a.Current()
	if err != nil || got.Revision != 41 {
		t.Fatalf("revision = %d, %v; want 41", got.Revision, err)
	}
}

// The state is read without the node lock (every peer request, every join,
// the poll), while the server or a CLI process writes it. A read that meets
// a write sees the state before or after it, never an error: on Windows a
// read that meets the rename onto cluster.json fails for a moment ("access
// denied", a sharing violation), and the reader rides that out. Nor does
// the file ever look missing meanwhile (the node takes a missing state for
// a leave, gone).
func TestStateReadWhileWritten(t *testing.T) {
	dir := t.TempDir()
	st := goodState()
	st.Revision = 1
	seed(t, dir, st)
	w := newStore(dir)
	path := filepath.Join(dir, filepath.FromSlash(StateFile))
	done := make(chan struct{})
	errs := make(chan error, 4)
	var wg sync.WaitGroup
	for range 4 {
		r := newStore(dir)
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-done:
					errs <- nil
					return
				default:
				}
				if _, err := r.Current(); err != nil {
					errs <- err
					return
				}
				if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
					errs <- err
					return
				}
				// Readers as the node has them: one a request, not a
				// spin. A reader that hardly lets go keeps a Windows
				// rename from finding the file closed within
				// replaceFile's second; on a loaded host each read holds
				// the file longer, so the readers leave it room.
				time.Sleep(5 * time.Millisecond)
			}
		}()
	}
	for i := range 300 {
		if _, err := w.Update(idW, func(s *State) error { s.Nodes[0].Serving = i%2 == 1; return nil }); err != nil {
			close(done)
			wg.Wait()
			t.Fatalf("write %d: %v", i, err)
		}
	}
	close(done)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a read beside the writes failed: %v", err)
		}
	}
}

func TestStateStoreSeesOutsideWrite(t *testing.T) {
	dir := t.TempDir()
	st := goodState()
	st.Revision = 1
	seed(t, dir, st)
	a, b := newStore(dir), newStore(dir)
	if got, _ := a.Current(); got.Revision != 1 {
		t.Fatalf("revision %d", got.Revision)
	}
	if _, err := b.Update(idW, func(*State) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got, _ := a.Current(); got.Revision != 2 {
		t.Fatalf("A still sees revision %d", got.Revision)
	}
}

func TestStateStoreIgnoresTempLeftovers(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, goodState())
	junk := filepath.Join(dir, "cluster", "cluster.json.tmp-1")
	if err := os.WriteFile(junk, []byte("garbage"), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := newStore(dir).Current()
	if err != nil || got.Revision != 5 {
		t.Fatalf("%+v, %v", got, err)
	}
}

func TestStateStoreOffer(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, goodState())
	s := newStore(dir)

	remote := goodState()
	remote.Revision = 8
	ok, err := s.Offer(remote, idW)
	if err != nil || !ok {
		t.Fatalf("offer = %v, %v", ok, err)
	}
	want, _ := encodeState(remote)
	if string(readBytes(t, dir)) != string(want) {
		t.Fatal("adopted state is not on disk exactly as received")
	}

	before := readBytes(t, dir)
	stale := goodState()
	stale.Revision = 3
	if ok, err := s.Offer(stale, idW); ok || err != nil {
		t.Fatalf("stale offer = %v, %v", ok, err)
	}
	foreign := goodState()
	foreign.ClusterID = strings.Repeat("e", 26)
	if ok, err := s.Offer(foreign, idW); ok || !errors.Is(err, ErrForeignCluster) {
		t.Fatalf("foreign offer = %v, %v", ok, err)
	}
	if string(readBytes(t, dir)) != string(before) {
		t.Fatal("a refused offer changed the file")
	}
}

func TestStateStoreRefusesWithoutMembership(t *testing.T) {
	dir := t.TempDir()
	s := newStore(dir)
	if _, err := s.Update(idW, func(*State) error { return nil }); !errors.Is(err, ErrNotMember) {
		t.Fatalf("update with no state: %v", err)
	}
	remote := goodState()
	if ok, err := s.Offer(remote, idW); ok || !errors.Is(err, ErrNotMember) {
		t.Fatalf("offer with no state: %v %v", ok, err)
	}
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(StateFile))); err == nil {
		t.Fatal("a refused offer created the state")
	}

	seed(t, dir, goodState())
	if err := os.WriteFile(filepath.Join(dir, filepath.FromSlash(LeftFile)), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update(idW, func(*State) error { return nil }); !errors.Is(err, ErrLeft) {
		t.Fatalf("update after leave: %v", err)
	}
	remote.Revision = 50
	if ok, err := s.Offer(remote, idW); ok || !errors.Is(err, ErrLeft) {
		t.Fatalf("offer after leave: %v %v", ok, err)
	}
}

func TestStateStoreRefusesWhenLeftMarkerUnreadable(t *testing.T) {
	dir := t.TempDir()
	seed(t, dir, goodState())
	s := newStore(dir)
	boom := errors.New("i/o error")
	s.stat = func(string) (os.FileInfo, error) { return nil, boom }
	before := readBytes(t, dir)
	if _, err := s.Update(idW, func(*State) error { return nil }); !errors.Is(err, boom) {
		t.Fatalf("update: %v", err)
	}
	remote := goodState()
	remote.Revision = 50
	if ok, err := s.Offer(remote, idW); ok || !errors.Is(err, boom) {
		t.Fatalf("offer: %v %v", ok, err)
	}
	if string(readBytes(t, dir)) != string(before) {
		t.Fatal("state changed although the left marker could not be checked")
	}
}

func TestCurrentWithoutCluster(t *testing.T) {
	_, err := newStore(t.TempDir()).Current()
	if !errors.Is(err, ErrNoCluster) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("err = %v", err)
	}
}

// HandoverRecorded answers what the state's own refusal goes by: no record,
// a record, or an error that is not "no record".
func TestHandoverRecorded(t *testing.T) {
	dir := t.TempDir()
	if rec, err := HandoverRecorded(dir); rec || err != nil {
		t.Fatalf("no record: %v, %v", rec, err)
	}
	if err := writeMarker(dir, HandoverFile, handoverMarker{ID: "x"}); err != nil {
		t.Fatal(err)
	}
	if rec, err := HandoverRecorded(dir); !rec || err != nil {
		t.Fatalf("a record: %v, %v", rec, err)
	}
	// A file where its folder belongs: Windows reads that path as missing.
	if runtime.GOOS == "windows" {
		return
	}
	bad := t.TempDir()
	if err := os.WriteFile(filepath.Join(bad, "cluster"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if rec, err := HandoverRecorded(bad); rec || err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("an unreadable folder: %v, %v", rec, err)
	}
}
