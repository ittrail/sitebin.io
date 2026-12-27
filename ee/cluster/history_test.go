//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
)

var t1 = t0.Add(2 * time.Hour)

// threeNodes is goodState with a third member, at (epoch, revision).
func threeNodes(epoch, revision uint64) State {
	st := goodState()
	st.Epoch, st.Revision = epoch, revision
	st.Nodes = append(st.Nodes, NodeEntry{ID: idX, Name: "node-c", Address: "127.0.0.1:7445", Serving: true, Fingerprint: fpX, JoinedAt: t0})
	return st
}

func markerExists(t *testing.T, dir, rel string) bool {
	t.Helper()
	ok, err := fileExists(abs(dir, rel))
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func TestPromoteWritesEpochPlusOneNamingSelf(t *testing.T) {
	dir := t.TempDir()
	seeded := threeNodes(3, 7)
	seed(t, dir, seeded)
	s := newStore(dir)
	var stored []State
	s.onStored = func(st State) { stored = append(stored, st) }

	got, err := s.Promote(idF, PromoteOptions{From: journal.Position{Epoch: 3, Seq: 41}, Kind: KindSwitchover, Serve: true, Now: t1, Checked: checkedOf(t, dir)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Epoch != 4 || got.Revision != 1 || got.Writer != idF {
		t.Fatalf("state at (%d, rev %d) naming %s", got.Epoch, got.Revision, got.Writer)
	}
	if got.Format != seeded.Format || got.ClusterID != seeded.ClusterID || len(got.Nodes) != len(seeded.Nodes) {
		t.Fatalf("the promoted state is not rev 7's: %+v", got)
	}
	for i, n := range got.Nodes {
		want := seeded.Nodes[i]
		if n.ID == idF {
			if !n.Serving {
				t.Fatal("the promoted node is not serving")
			}
			want.Serving = true
		}
		if !reflect.DeepEqual(n, want) {
			t.Fatalf("node %d = %+v, want %+v", i, n, want)
		}
	}
	last := got.History[len(got.History)-1]
	if want := (EpochEntry{Epoch: 4, Writer: idF, Kind: KindSwitchover, FromEpoch: 3, FromSeq: 41, At: t1}); !reflect.DeepEqual(last, want) {
		t.Fatalf("history entry = %+v, want %+v", last, want)
	}
	disk, err := s.Current()
	if err != nil || !reflect.DeepEqual(disk, got) {
		t.Fatalf("disk %+v (%v) != returned %+v", disk, err, got)
	}
	if len(stored) != 1 || !reflect.DeepEqual(stored[0], got) {
		t.Fatalf("stored = %+v", stored)
	}
	var p promotedMarker
	if ok, err := readMarker(dir, PromotedFile, &p); err != nil || !ok || p.Epoch != 4 {
		t.Fatalf("promoted marker = %+v, %v, %v", p, ok, err)
	}
	if !markerExists(t, dir, StartContainersFile) {
		t.Fatal("no start-containers marker")
	}

	// Without Serve, the node's serving flag stays as it was.
	dir2 := t.TempDir()
	seed(t, dir2, threeNodes(3, 7))
	got, err = newStore(dir2).Promote(idF, PromoteOptions{From: journal.Position{Epoch: 3, Seq: 41}, Kind: KindPromote, Now: t1, Checked: checkedOf(t, dir2)})
	if err != nil {
		t.Fatal(err)
	}
	if e, _ := got.Node(idF); e.Serving {
		t.Fatal("a promotion without Serve put the node in rotation")
	}
	if last := got.History[len(got.History)-1]; last.Kind != KindPromote || last.Epoch != 4 {
		t.Fatalf("history entry = %+v", last)
	}
}

func TestPromoteRefuses(t *testing.T) {
	from := journal.Position{Epoch: 3, Seq: 41}
	cases := []struct {
		name  string
		self  string
		kind  string
		from  journal.Position
		setup func(t *testing.T, dir string)
		err   error
	}{
		{"by the writer", idW, KindSwitchover, from, nil, ErrAlreadyWriter},
		{"by an unlisted node", idX, KindSwitchover, from, nil, ErrNotMember},
		{"kind init", idF, KindInit, from, nil, errAny},
		{"kind resume", idF, KindResume, from, nil, errAny},
		{"no kind", idF, "", from, nil, errAny},
		{"from a later epoch", idF, KindPromote, journal.Position{Epoch: 4, Seq: 1}, nil, errAny},
		{"left", idF, KindSwitchover, from, func(t *testing.T, dir string) {
			if err := os.WriteFile(abs(dir, LeftFile), nil, 0o600); err != nil {
				t.Fatal(err)
			}
		}, ErrLeft},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			st := goodState()
			st.Epoch, st.Revision = 3, 7
			seed(t, dir, st)
			if c.setup != nil {
				c.setup(t, dir)
			}
			before := readBytes(t, dir)
			s := newStore(dir)
			s.onStored = func(State) { t.Fatal("a refused promotion stored a state") }
			_, err := s.Promote(c.self, PromoteOptions{From: c.from, Kind: c.kind, Serve: true, Now: t1, Checked: checkedOf(t, dir)})
			if err == nil || (c.err != errAny && !errors.Is(err, c.err)) {
				t.Fatalf("err = %v, want %v", err, c.err)
			}
			if string(readBytes(t, dir)) != string(before) {
				t.Fatal("a refused promotion changed the state")
			}
			for _, m := range []string{PromotedFile, StartContainersFile} {
				if markerExists(t, dir, m) {
					t.Fatalf("a refused promotion wrote %s", m)
				}
			}
		})
	}
	t.Run("no cluster", func(t *testing.T) {
		dir := t.TempDir()
		checked := StateMark{Epoch: 3, Writer: idW, Revision: 7}
		if _, err := newStore(dir).Promote(idF, PromoteOptions{From: from, Kind: KindPromote, Checked: checked}); !errors.Is(err, ErrNotMember) {
			t.Fatalf("err = %v", err)
		}
		if markerExists(t, dir, StateFile) || markerExists(t, dir, PromotedFile) || markerExists(t, dir, StartContainersFile) {
			t.Fatal("a refused promotion wrote a file")
		}
	})
}

// checkedOf is the state in dir as a promotion checks it
// (PromoteOptions.Checked).
func checkedOf(t *testing.T, dir string) StateMark {
	t.Helper()
	st, err := NewStateStore(dir).Current()
	if err != nil {
		t.Fatal(err)
	}
	return st.Mark()
}

// A promotion whose state moved between the caller's check and the node
// lock (another epoch adopted, another writer, a revision written) is
// refused with nothing written, and so is one that names no checked state:
// an epoch is never taken from a state it was not decided on.
func TestPromoteRefusesAStateThatMoved(t *testing.T) {
	from := journal.Position{Epoch: 3, Seq: 41}
	for _, c := range []struct {
		name string
		move func(*State)
		want error
	}{
		{"another epoch adopted", func(s *State) { s.Epoch, s.Revision = 4, 1 }, ErrStateMoved},
		{"another writer", func(s *State) { s.Writer = idX }, ErrStateMoved},
		{"another revision", func(s *State) { s.Revision++ }, ErrStateMoved},
		{"no checked state", nil, errAny},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := t.TempDir()
			seed(t, dir, threeNodes(3, 7))
			checked := checkedOf(t, dir)
			if c.move != nil {
				rewriteState(t, dir, c.move)
			} else {
				checked = StateMark{}
			}
			before := readBytes(t, dir)
			s := newStore(dir)
			s.onStored = func(State) { t.Fatal("a refused promotion stored a state") }
			_, err := s.Promote(idF, PromoteOptions{From: from, Kind: KindSwitchover, Now: t1, Checked: checked})
			if err == nil || (c.want != errAny && !errors.Is(err, c.want)) {
				t.Fatalf("err = %v, want %v", err, c.want)
			}
			if string(readBytes(t, dir)) != string(before) {
				t.Fatal("a refused promotion changed the state")
			}
			for _, m := range []string{PromotedFile, StartContainersFile} {
				if markerExists(t, dir, m) {
					t.Fatalf("a refused promotion wrote %s", m)
				}
			}
		})
	}
}

func TestBumpEpoch(t *testing.T) {
	at5 := func(t *testing.T) (string, *StateStore) {
		dir := t.TempDir()
		st := goodState()
		st.Epoch, st.Revision = 5, 3
		st.History = []EpochEntry{{Epoch: 5, Writer: idW, Kind: KindPromote, FromEpoch: 4, FromSeq: 2, At: t0}}
		seed(t, dir, st)
		return dir, newStore(dir)
	}

	t.Run("restore", func(t *testing.T) {
		_, s := at5(t)
		var stored int
		s.onStored = func(State) { stored++ }
		got, err := s.BumpEpoch(idW, KindRestore, t1)
		if err != nil {
			t.Fatal(err)
		}
		if got.Epoch != 6 || got.Revision != 1 || got.Writer != idW || len(got.History) != 2 {
			t.Fatalf("state = %+v", got)
		}
		if want := (EpochEntry{Epoch: 6, Writer: idW, Kind: KindRestore, At: t1}); !reflect.DeepEqual(got.History[1], want) {
			t.Fatalf("entry = %+v, want %+v", got.History[1], want)
		}
		if disk, err := s.Current(); err != nil || !reflect.DeepEqual(disk, got) || stored != 1 {
			t.Fatalf("disk %+v (%v), stored %d", disk, err, stored)
		}
	})

	t.Run("resume", func(t *testing.T) {
		dir, s := at5(t)
		// A resume runs while a switchover's freeze holds the state:
		// it is the way out of an unknown outcome.
		if err := writeMarker(dir, HandoverFile, map[string]string{"step": "unknown"}); err != nil {
			t.Fatal(err)
		}
		got, err := s.BumpEpoch(idW, KindResume, t1, journal.Position{Epoch: 5, Seq: 9})
		if err != nil {
			t.Fatal(err)
		}
		if got.Epoch != 7 || got.Revision != 1 || got.Writer != idW {
			t.Fatalf("state = %+v", got)
		}
		if want := (EpochEntry{Epoch: 7, Writer: idW, Kind: KindResume, FromEpoch: 5, FromSeq: 9, At: t1}); !reflect.DeepEqual(got.History[1], want) {
			t.Fatalf("entry = %+v, want %+v", got.History[1], want)
		}
	})

	refusals := []struct {
		name string
		self string
		kind string
		from []journal.Position
		err  error
	}{
		{"resume without from", idW, KindResume, nil, errAny},
		{"resume with two", idW, KindResume, []journal.Position{{Epoch: 5, Seq: 9}, {Epoch: 5, Seq: 10}}, errAny},
		{"restore with from", idW, KindRestore, []journal.Position{{Epoch: 5, Seq: 9}}, errAny},
		{"kind switchover", idW, KindSwitchover, []journal.Position{{Epoch: 5, Seq: 9}}, errAny},
		{"kind init", idW, KindInit, nil, errAny},
		{"by a follower", idF, KindRestore, nil, ErrNotWriter},
		{"resume from a later epoch", idW, KindResume, []journal.Position{{Epoch: 7, Seq: 1}}, errAny},
		// A resume ends the writer's own epoch: its from is (E, N), never
		// an epoch this writer did not hold, although Validate would
		// accept both of these.
		{"resume from the next epoch", idW, KindResume, []journal.Position{{Epoch: 6, Seq: 1}}, errAny},
		{"resume from an earlier epoch", idW, KindResume, []journal.Position{{Epoch: 4, Seq: 2}}, errAny},
	}
	for _, c := range refusals {
		t.Run(c.name, func(t *testing.T) {
			dir, s := at5(t)
			s.onStored = func(State) { t.Fatal("a refused bump stored a state") }
			before := readBytes(t, dir)
			if _, err := s.BumpEpoch(c.self, c.kind, t1, c.from...); err == nil || (c.err != errAny && !errors.Is(err, c.err)) {
				t.Fatalf("err = %v, want %v", err, c.err)
			}
			if string(readBytes(t, dir)) != string(before) {
				t.Fatal("a refused bump changed the state")
			}
		})
	}
}

func TestHistoryBounded(t *testing.T) {
	dir := t.TempDir()
	st := goodState()
	st.Epoch, st.Revision = 1, 1
	st.History = []EpochEntry{{Epoch: 1, Writer: idW, Kind: KindInit, At: t0}}
	seed(t, dir, st)
	s := newStore(dir)
	for i := range 20 {
		cur, err := s.Current()
		if err != nil {
			t.Fatal(err)
		}
		self := idF
		if cur.Writer == idF {
			self = idW
		}
		if _, err := s.Promote(self, PromoteOptions{From: journal.Position{Epoch: cur.Epoch, Seq: uint64(i)}, Kind: KindSwitchover, Now: t1, Checked: cur.Mark()}); err != nil {
			t.Fatalf("promotion %d: %v", i, err)
		}
	}
	got, err := s.Current()
	if err != nil {
		t.Fatal(err)
	}
	if got.Epoch != 21 || len(got.History) != maxHistory {
		t.Fatalf("epoch %d with %d entries", got.Epoch, len(got.History))
	}
	for i, e := range got.History {
		if e.Epoch != uint64(6+i) {
			t.Fatalf("entry %d is epoch %d, want %d (oldest dropped, newest last)", i, e.Epoch, 6+i)
		}
	}
	// An ordinary update keeps the history as it is.
	after, err := s.Update(got.Writer, func(s *State) error { s.Nodes[0].Version = "v2"; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(after.History, got.History) {
		t.Fatal("an update changed the history")
	}
}

func TestEpochStartAndTakenAt(t *testing.T) {
	st := State{Epoch: 6, History: []EpochEntry{
		{Epoch: 1, Writer: idW, Kind: KindInit},
		{Epoch: 4, Writer: idF, Kind: KindSwitchover, FromEpoch: 3, FromSeq: 41},
		{Epoch: 5, Writer: idW, Kind: KindPromote, FromEpoch: 4, FromSeq: 7},
		{Epoch: 6, Writer: idW, Kind: KindResume, FromEpoch: 3, FromSeq: 41},
	}}
	if p, ok := st.EpochStart(4); !ok || p != (journal.Position{Epoch: 3, Seq: 41}) {
		t.Fatalf("EpochStart(4) = %v, %v", p, ok)
	}
	if seq, ok := st.TakenAt(4); !ok || seq != 7 {
		t.Fatalf("TakenAt(4) = %d, %v", seq, ok)
	}
	// A promote entry answers TakenAt for the epoch it took, but starts no
	// epoch a follower may continue into.
	if _, ok := st.EpochStart(5); ok {
		t.Fatal("a promote epoch answers EpochStart")
	}
	if seq, ok := st.TakenAt(3); !ok || seq != 41 {
		t.Fatalf("TakenAt(3) = %d, %v", seq, ok)
	}
	// Nor do an init or a resume entry.
	for _, e := range []uint64{1, 6} {
		if _, ok := st.EpochStart(e); ok {
			t.Fatalf("EpochStart(%d) answered", e)
		}
	}
	for _, e := range []uint64{0, 2, 5, 6, 9} {
		if _, ok := st.TakenAt(e); ok {
			t.Fatalf("TakenAt(%d) answered", e)
		}
	}
	for _, e := range []uint64{0, 2, 9} {
		if _, ok := st.EpochStart(e); ok {
			t.Fatalf("EpochStart(%d) answered", e)
		}
	}

	// Two entries name epoch 3: the one with the highest epoch decides.
	st.History[3].FromSeq = 50
	if seq, ok := st.TakenAt(3); !ok || seq != 50 {
		t.Fatalf("TakenAt(3) = %d, %v; want the epoch-6 entry's 50", seq, ok)
	}
	// A restore has no from, and so takes no epoch.
	rs := State{Epoch: 2, History: []EpochEntry{{Epoch: 1, Writer: idW, Kind: KindInit}, {Epoch: 2, Writer: idW, Kind: KindRestore}}}
	if _, ok := rs.TakenAt(0); ok {
		t.Fatal("TakenAt(0) answered")
	}
	if _, ok := rs.TakenAt(1); ok {
		t.Fatal("a restore took epoch 1")
	}
}

func TestValidateHistory(t *testing.T) {
	good := func() State {
		st := goodState()
		st.Epoch = 6
		st.History = []EpochEntry{
			{Epoch: 1, Writer: idW, Kind: KindInit, At: t0},
			{Epoch: 3, Writer: idF, Kind: KindSwitchover, FromEpoch: 1, FromSeq: 4, At: t0},
			{Epoch: 4, Writer: idW, Kind: KindRestore, At: t0},
			{Epoch: 6, Writer: idW, Kind: KindResume, FromEpoch: 4, FromSeq: 2, At: t0},
		}
		return st
	}
	full := func(n int) func(*State) {
		return func(s *State) {
			s.Epoch = uint64(n)
			s.History = nil
			for i := 1; i <= n; i++ {
				s.History = append(s.History, EpochEntry{Epoch: uint64(i), Writer: idW, Kind: KindPromote, FromEpoch: uint64(i - 1)})
			}
		}
	}
	cases := []struct {
		name string
		mod  func(*State)
		ok   bool
	}{
		{"no history", func(s *State) { s.History = nil }, true},
		{"good, the last entry at the epoch", func(*State) {}, true},
		{"last entry below the epoch", func(s *State) { s.Epoch = 9 }, true},
		{"decreasing", func(s *State) { s.History[1].Epoch = 5 }, false},
		{"repeated", func(s *State) { s.History[2].Epoch = 3 }, false},
		{"past the epoch", func(s *State) { s.Epoch = 5 }, false},
		{"unknown kind", func(s *State) { s.History[1].Kind = "failover" }, false},
		{"no kind", func(s *State) { s.History[1].Kind = "" }, false},
		{"from its own epoch", func(s *State) { s.History[1].FromEpoch = 3 }, false},
		{"from a later epoch", func(s *State) { s.History[3].FromEpoch = 7 }, false},
		{"epoch zero entry", func(s *State) { s.History[0].Epoch = 0 }, false},
		{"16 entries", full(16), true},
		{"17 entries", full(17), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := good()
			c.mod(&s)
			if err := s.Validate(); (err == nil) != c.ok {
				t.Fatalf("Validate = %v, want ok=%v", err, c.ok)
			}
		})
	}
}

func TestInitWritesTheInitEntry(t *testing.T) {
	dir := t.TempDir()
	st, err := Init(dir, initOpts())
	if err != nil {
		t.Fatal(err)
	}
	want := []EpochEntry{{Epoch: 1, Writer: st.Writer, Kind: KindInit, At: initNow}}
	if !reflect.DeepEqual(st.History, want) {
		t.Fatalf("history = %+v, want %+v", st.History, want)
	}
	disk, err := NewStateStore(dir).Current()
	if err != nil || !reflect.DeepEqual(disk.History, want) {
		t.Fatalf("on disk: %+v, %v", disk.History, err)
	}
	// The entry has no from: its fields are left out, as they are of a state
	// without history.
	b := readBytes(t, dir)
	if !strings.Contains(string(b), `"history"`) || strings.Contains(string(b), "from_epoch") || strings.Contains(string(b), "from_seq") {
		t.Fatalf("cluster.json = %s", b)
	}
	plain, err := encodeState(goodState())
	if err != nil || strings.Contains(string(plain), "history") {
		t.Fatalf("a state without history encodes %s (%v)", plain, err)
	}
}

func TestAdoptOfAPromotedState(t *testing.T) {
	// T (node-b) promotes itself from (3, rev 9); node-c and the old writer
	// node-a, both still at (3, rev 9), adopt the promoted state from T.
	dirT := t.TempDir()
	seed(t, dirT, threeNodes(3, 9))
	promoted, err := newStore(dirT).Promote(idF, PromoteOptions{From: journal.Position{Epoch: 3, Seq: 12}, Kind: KindPromote, Now: t1, Checked: checkedOf(t, dirT)})
	if err != nil {
		t.Fatal(err)
	}
	if promoted.Epoch != 4 || promoted.Revision != 1 {
		t.Fatalf("promoted = (%d, rev %d)", promoted.Epoch, promoted.Revision)
	}
	if ok, err := Adopt(threeNodes(3, 9), promoted, idF); !ok || err != nil {
		t.Fatalf("Adopt = %v, %v", ok, err)
	}
	for _, self := range []struct{ id, fp string }{{idX, fpX}, {idW, fpW}} {
		dir := t.TempDir()
		seed(t, dir, threeNodes(3, 9))
		s := newStore(dir)
		s.self = &selfRef{id: self.id, fingerprint: self.fp}
		adopted, removed, err := s.offer(promoted, idF)
		if err != nil || !adopted || removed {
			t.Fatalf("node %s: adopted %v removed %v err %v", self.id[:1], adopted, removed, err)
		}
		want, _ := encodeState(promoted)
		if string(readBytes(t, dir)) != string(want) {
			t.Fatalf("node %s: the promoted state is not on disk as received", self.id[:1])
		}
	}
}

func TestTakeMarker(t *testing.T) {
	dir := t.TempDir()
	if ok, err := takeMarker(dir, StartContainersFile); ok || err != nil {
		t.Fatalf("absent: %v, %v", ok, err)
	}
	if ok, err := readMarker(dir, StartContainersFile, nil); ok || err != nil {
		t.Fatalf("read absent: %v, %v", ok, err)
	}
	if err := writeMarker(dir, StartContainersFile, nil); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(abs(dir, StartContainersFile)); err != nil || len(b) != 0 {
		t.Fatalf("a nil marker holds %q (%v)", b, err)
	}
	if ok, err := readMarker(dir, StartContainersFile, nil); !ok || err != nil {
		t.Fatalf("read present: %v, %v", ok, err)
	}
	if ok, err := takeMarker(dir, StartContainersFile); !ok || err != nil {
		t.Fatalf("present: %v, %v", ok, err)
	}
	if markerExists(t, dir, StartContainersFile) {
		t.Fatal("the marker is still there")
	}
	if ok, err := takeMarker(dir, StartContainersFile); ok || err != nil {
		t.Fatalf("taken twice: %v, %v", ok, err)
	}

	// A JSON marker reads back.
	if err := writeMarker(dir, PromotedFile, promotedMarker{Epoch: 7}); err != nil {
		t.Fatal(err)
	}
	var p promotedMarker
	if ok, err := readMarker(dir, PromotedFile, &p); !ok || err != nil || p.Epoch != 7 {
		t.Fatalf("read %+v: %v, %v", p, ok, err)
	}
	if b, _ := os.ReadFile(abs(dir, PromotedFile)); strings.TrimSpace(string(b)) != `{"epoch":7}` {
		t.Fatalf("promoted.json = %s", b)
	}

	// A marker that cannot be removed or read is an error, never "absent".
	blocked := abs(dir, ResumeFile)
	if err := os.MkdirAll(filepath.Join(blocked, "x"), 0o700); err != nil {
		t.Fatal(err)
	}
	if ok, err := takeMarker(dir, ResumeFile); ok || err == nil {
		t.Fatalf("an unremovable marker: %v, %v", ok, err)
	}
	if !markerExists(t, dir, ResumeFile) {
		t.Fatal("the unremovable marker is gone")
	}
	var v struct{}
	if ok, err := readMarker(dir, ResumeFile, &v); ok || err == nil {
		t.Fatalf("an unreadable marker: %v, %v", ok, err)
	}
	if err := os.WriteFile(abs(dir, PendingFile), []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, err := readMarker(dir, PendingFile, &v); ok || err == nil {
		t.Fatalf("an undecodable marker: %v, %v", ok, err)
	}
}

// StartContainersDue says whether the writer start owes its projects a
// restart (the marker Promote writes), and StartContainersDone removes the
// marker once the restart was made, not before.
func TestStartContainersDueAndDone(t *testing.T) {
	w := newWriter(t, "node-a", Options{})
	if w.node.StartContainersDue() {
		t.Fatal("due without the marker")
	}
	if err := writeMarker(w.dir, StartContainersFile, nil); err != nil {
		t.Fatal(err)
	}
	if !w.node.StartContainersDue() {
		t.Fatal("not due with the marker")
	}
	if !w.node.StartContainersDue() {
		t.Fatal("asking took the marker")
	}
	if err := w.node.StartContainersDone(); err != nil {
		t.Fatal(err)
	}
	if markerExists(t, w.dir, StartContainersFile) || w.node.StartContainersDue() {
		t.Fatal("the marker is still there after Done")
	}
	if err := w.node.StartContainersDone(); err != nil {
		t.Fatalf("Done without the marker: %v", err)
	}
	// FormerWriter is a stub until the follower start knows.
	if w.node.FormerWriter() {
		t.Fatal("FormerWriter answers true before it is implemented")
	}
}

// lockProbe is a marker type whose decoding starts a goroutine that waits
// for the node lock and then reports whether the marker file still exists.
type lockProbe struct {
	ID    string `json:"id"`
	probe func()
}

func (p *lockProbe) UnmarshalJSON(b []byte) error {
	var plain struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(b, &plain); err != nil {
		return err
	}
	p.ID = plain.ID
	if p.probe != nil {
		p.probe()
	}
	return nil
}

func TestTakeMarkerInto(t *testing.T) {
	dir := t.TempDir()
	path := abs(dir, SwitchRequestFile)

	var v lockProbe
	if ok, bad, err := takeMarkerInto(dir, SwitchRequestFile, &v); ok || bad != nil || err != nil {
		t.Fatalf("absent: %v, %v, %v", ok, bad, err)
	}

	if err := writeMarker(dir, SwitchRequestFile, map[string]string{"id": "req-1"}); err != nil {
		t.Fatal(err)
	}
	// The decode runs while takeMarkerInto holds the node lock. A goroutine
	// started then gets the lock only once the take released it, and by then
	// the marker must be gone: read and removal are one lock hold.
	type sight struct {
		exists bool
		err    error
	}
	seen := make(chan sight, 1)
	probed := false
	v = lockProbe{probe: func() {
		probed = true
		go func() {
			var s sight
			s.err = withNodeLock(dir, func() error {
				var err error
				s.exists, err = fileExists(path)
				return err
			})
			seen <- s
		}()
	}}
	ok, bad, err := takeMarkerInto(dir, SwitchRequestFile, &v)
	if probed {
		// Wait for the probe first, so it never outlives the test.
		select {
		case s := <-seen:
			if s.err != nil {
				t.Fatal(s.err)
			}
			if s.exists {
				t.Fatal("the marker was still there when the node lock came free")
			}
		case <-time.After(30 * time.Second):
			t.Fatal("the node lock was not released")
		}
	}
	if !ok || bad != nil || err != nil || v.ID != "req-1" || !probed {
		t.Fatalf("take = %v, %v, %v, %+v (decoded %v)", ok, bad, err, v, probed)
	}
	if markerExists(t, dir, SwitchRequestFile) {
		t.Fatal("the marker is still there")
	}

	// An undecodable marker is taken in the same hold and answered as
	// bad, with what decoded before the error.
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	v = lockProbe{}
	if ok, bad, err := takeMarkerInto(dir, SwitchRequestFile, &v); !ok || bad == nil || err != nil {
		t.Fatalf("undecodable: %v, %v, %v", ok, bad, err)
	}
	if markerExists(t, dir, SwitchRequestFile) {
		t.Fatal("an undecodable marker was left")
	}
	var req SwitchRequest
	if err := os.WriteFile(path, []byte(`{"id":"req-2","target":"node-f1","at":"yesterday"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if ok, bad, err := takeMarkerInto(dir, SwitchRequestFile, &req); !ok || bad == nil || err != nil || req.ID != "req-2" {
		t.Fatalf("a request with a bad time: %v, %v, %v, %+v", ok, bad, err, req)
	}
	if markerExists(t, dir, SwitchRequestFile) {
		t.Fatal("a request with a bad time was left")
	}
}

// However often a writer has resumed, the history says how it took over: which
// databases it lacks, and which it has started, goes by that.
func TestTheHistoryKeepsHowTheWriterTookOver(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	st := goodState()
	st.Epoch, st.Revision, st.Writer = 1, 1, idF
	st.History = []EpochEntry{{Epoch: 1, Writer: idF, Kind: KindInit, At: t0}}
	seed(t, dir, st)
	s := newStore(dir)
	cur, err := s.Current()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Promote(idW, PromoteOptions{From: journal.Position{Epoch: 1, Seq: 3}, Kind: KindPromote, Now: t1, Checked: cur.Mark()}); err != nil {
		t.Fatal(err)
	}
	for i := range 2 * maxHistory {
		if cur, err = s.Current(); err != nil {
			t.Fatal(err)
		}
		if cur, err = s.BumpEpoch(idW, KindResume, t1, journal.Position{Epoch: cur.Epoch, Seq: uint64(i)}); err != nil {
			t.Fatalf("resume %d: %v", i, err)
		}
		if took, ok := tookOver(cur, idW); !ok || took.Kind != KindPromote || took.Epoch != 2 {
			t.Fatalf("after %d resumes the writer took over by %+v, %v", i+1, took, ok)
		}
	}
	if len(cur.History) != maxHistory || cur.History[maxHistory-1].Epoch != cur.Epoch || cur.History[1].Epoch != cur.Epoch-2*(maxHistory-2) {
		t.Errorf("the history is %+v", cur.History)
	}
	// The next writer's own counts from then on.
	if cur, err = s.Promote(idF, PromoteOptions{From: journal.Position{Epoch: cur.Epoch, Seq: 1}, Kind: KindSwitchover, Now: t1, Checked: cur.Mark()}); err != nil {
		t.Fatal(err)
	}
	if len(cur.History) != maxHistory || cur.History[0].Kind != KindResume {
		t.Errorf("after a switchover the history is %+v", cur.History)
	}
}
