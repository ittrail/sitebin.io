//go:build ee

package cluster

import (
	"errors"
	"fmt"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
)

// EpochEntry records how the writer of one epoch took over. The
// history in cluster.json is the one source for the set-aside cut, a
// follower's continuity across a switchover and the console's history.
type EpochEntry struct {
	Epoch  uint64 `json:"epoch"`
	Writer string `json:"writer"`
	Kind   string `json:"kind"` // KindInit | KindSwitchover | KindPromote | KindRestore | KindResume
	// FromEpoch and FromSeq are the journal position the epoch was taken at:
	// the handover position of a switchover or a resume, the new writer's
	// applied position of a promotion. An init or a restore has none.
	FromEpoch uint64    `json:"from_epoch,omitempty"`
	FromSeq   uint64    `json:"from_seq,omitempty"`
	At        time.Time `json:"at"`
}

// The kinds of epoch entries.
const (
	KindInit       = "init"
	KindSwitchover = "switchover"
	KindPromote    = "promote"
	KindRestore    = "restore"
	KindResume     = "resume"
)

// maxHistory bounds the history: a new entry drops the oldest beyond it
// (appendHistory).
const maxHistory = 16

// ErrAlreadyWriter: a promotion asked of the node that is the writer already.
var ErrAlreadyWriter = errors.New("cluster: this node is the writer already")

// ErrStateMoved: the state a promotion was checked against is not the state
// any more (PromoteOptions.Checked). Nothing was written.
var ErrStateMoved = errors.New("cluster: the cluster state moved since the promotion was checked; nothing was promoted")

// StateMark names one version of the cluster state: its epoch, its writer
// and its revision.
type StateMark struct {
	Epoch    uint64
	Writer   string
	Revision uint64
}

// Mark is st's StateMark.
func (st State) Mark() StateMark {
	return StateMark{Epoch: st.Epoch, Writer: st.Writer, Revision: st.Revision}
}

func validKind(k string) bool {
	switch k {
	case KindInit, KindSwitchover, KindPromote, KindRestore, KindResume:
		return true
	}
	return false
}

// validateHistory checks the history's invariants; a state without one is
// valid (a state written before histories).
func (s State) validateHistory() error {
	if len(s.History) > maxHistory {
		return fmt.Errorf("cluster: the state's history holds more than %d entries", maxHistory)
	}
	var last uint64
	for i, e := range s.History {
		if !validKind(e.Kind) {
			return fmt.Errorf("cluster: history entry %d has an unknown kind", i)
		}
		if i > 0 && e.Epoch <= last {
			return errors.New("cluster: the history's epochs do not increase")
		}
		if e.FromEpoch >= e.Epoch {
			return fmt.Errorf("cluster: history entry %d is taken from an epoch not before its own", i)
		}
		last = e.Epoch
	}
	if last > s.Epoch {
		return errors.New("cluster: the history names an epoch past the state's")
	}
	return nil
}

// appendHistory returns h with e appended, the oldest entries beyond
// maxHistory dropped. The one by which the writer took over stays, however often
// it has resumed since: what it lacks, and what it has started, goes by it
// (tookOver). h itself is never changed.
func appendHistory(h []EpochEntry, e EpochEntry) []EpochEntry {
	out := make([]EpochEntry, 0, len(h)+1)
	out = append(out, h...)
	out = append(out, e)
	if drop := len(out) - maxHistory; drop > 0 {
		took, ok := tookOver(State{History: out}, e.Writer)
		if out = out[drop:]; ok && took.Epoch < out[0].Epoch {
			out[0] = took
		}
	}
	return out
}

// EpochStart answers the handover position epoch was taken at, when its
// entry is a switchover: the only kind a follower may continue into without
// a reset.
func (s State) EpochStart(epoch uint64) (journal.Position, bool) {
	for _, e := range s.History {
		if e.Epoch == epoch && e.Kind == KindSwitchover {
			return journal.Position{Epoch: e.FromEpoch, Seq: e.FromSeq}, true
		}
	}
	return journal.Position{}, false
}

// TakenAt answers the seq at which epoch's writer lost the cluster: the
// from_seq of the entry with the highest epoch among those taken from epoch
// (a switchover from (E, N) and a later resume from (E, N) both name E).
// An entry without a from (init, restore) takes no epoch, so epoch 0 is never
// answered.
func (s State) TakenAt(epoch uint64) (uint64, bool) {
	by, ok := s.takenBy(epoch)
	return by.FromSeq, ok
}

// takenBy is the entry that took epoch, the one TakenAt reads: the entry
// with the highest epoch among those taken from it. Epoch 0 has none.
func (s State) takenBy(epoch uint64) (EpochEntry, bool) {
	if epoch == 0 {
		return EpochEntry{}, false
	}
	var by EpochEntry
	found := false
	for _, e := range s.History {
		if e.FromEpoch == epoch && (!found || e.Epoch > by.Epoch) {
			found, by = true, e
		}
	}
	return by, found
}

// endedInSwitchover reports whether a completed switchover ended epoch: the
// entry that took it is a switchover. A promotion, a resume, a restore (it
// takes no epoch) or an end the history no longer holds is not one.
func (s State) endedInSwitchover(epoch uint64) bool {
	by, ok := s.takenBy(epoch)
	return ok && by.Kind == KindSwitchover
}

// PromoteOptions describe a promotion of this node to the writer.
type PromoteOptions struct {
	// From is the position the epoch is taken at (the entry's from).
	From journal.Position
	// Kind is KindSwitchover or KindPromote.
	Kind string
	// Serve puts the node in rotation.
	Serve bool
	// Now is the entry's time; the store's clock when zero.
	Now time.Time
	// Checked is the state the caller checked the promotion against.
	// Promote reads the state again under the node lock and refuses with
	// ErrStateMoved unless it is still that one: an epoch is only ever
	// taken from the state it was decided on, never from one adopted,
	// resumed or changed in between. Required: its zero value refuses.
	Checked StateMark
}

// Promote makes self the writer of epoch + 1 (revision 1), from the state
// this node holds: for a switchover the copy it adopted from the old writer.
// Every other field stays as it is; the history gains the entry. The state
// read under the node lock must still be o.Checked (ErrStateMoved).
//
// Under the node lock, after Validate, it writes PromotedFile, then
// StartContainersFile, then the state, each durably. A failure before the
// state leaves the markers, and both are harmless: the promoted marker counts
// only while it names the state's epoch, and the containers marker only bumps
// restart_seq.
func (s *StateStore) Promote(self string, o PromoteOptions) (State, error) {
	if o.Kind != KindSwitchover && o.Kind != KindPromote {
		return State{}, fmt.Errorf("cluster: a promotion is a %s or a %s, not %q", KindSwitchover, KindPromote, o.Kind)
	}
	if o.Checked.Epoch == 0 {
		return State{}, errors.New("cluster: a promotion needs the state it was checked against")
	}
	now := o.Now
	if now.IsZero() {
		now = s.now()
	}
	var out State
	err := withNodeLock(s.dir, func() error {
		cur, err := s.readMember()
		if err != nil {
			return err
		}
		if _, ok := cur.Node(self); !ok {
			return ErrNotMember
		}
		if cur.Writer == self {
			return ErrAlreadyWriter
		}
		if cur.Mark() != o.Checked {
			return ErrStateMoved
		}
		next := cur
		next.Epoch = cur.Epoch + 1 // cur is valid, so epoch + 2 does not wrap
		next.Writer = self
		next.Revision = 1
		next.UpdatedAt = now
		next.Nodes = append([]NodeEntry(nil), cur.Nodes...)
		if o.Serve {
			for i := range next.Nodes {
				if next.Nodes[i].ID == self {
					next.Nodes[i].Serving = true
				}
			}
		}
		next.History = appendHistory(cur.History, EpochEntry{
			Epoch: next.Epoch, Writer: self, Kind: o.Kind,
			FromEpoch: o.From.Epoch, FromSeq: o.From.Seq, At: now,
		})
		if err := next.Validate(); err != nil {
			return err
		}
		if err := writeMarker(s.dir, PromotedFile, promotedMarker{Epoch: next.Epoch}); err != nil {
			return err
		}
		if err := writeMarker(s.dir, StartContainersFile, nil); err != nil {
			return err
		}
		if err := s.writeLocked(next); err != nil {
			return err
		}
		out = next
		return nil
	})
	return out, err
}

// BumpEpoch lets the writer move to a new epoch naming itself, revision 1: a
// restore is epoch + 1 with no from, a resume epoch + 2 from
// exactly one position, the handover position (E, N) of the switchover it
// ends, in the writer's own epoch E. A resume runs while
// HandoverFile freezes the state: it is
// the way out of an unknown outcome.
func (s *StateStore) BumpEpoch(self, kind string, now time.Time, from ...journal.Position) (State, error) {
	var step uint64
	switch kind {
	case KindRestore:
		if len(from) != 0 {
			return State{}, errors.New("cluster: a restore epoch is taken from no position")
		}
		step = 1
	case KindResume:
		if len(from) != 1 {
			return State{}, errors.New("cluster: a resume epoch is taken from exactly one position")
		}
		step = 2
	default:
		return State{}, fmt.Errorf("cluster: an epoch bump is a %s or a %s, not %q", KindRestore, KindResume, kind)
	}
	if now.IsZero() {
		now = s.now()
	}
	entry := EpochEntry{Writer: self, Kind: kind, At: now}
	if len(from) == 1 {
		entry.FromEpoch, entry.FromSeq = from[0].Epoch, from[0].Seq
	}
	var out State
	err := withNodeLock(s.dir, func() error {
		cur, err := s.readMember()
		if err != nil {
			return err
		}
		if cur.Writer != self {
			return ErrNotWriter
		}
		if kind == KindResume && entry.FromEpoch != cur.Epoch {
			// The handover position is in the writer's own epoch, (E, N):
			// any other epoch would make TakenAt answer for an epoch this
			// writer never held.
			return errors.New("cluster: a resume epoch is taken from a position in the writer's own epoch")
		}
		next := cur
		next.Epoch = cur.Epoch + step // cur is valid, so epoch + 2 does not wrap
		next.Revision = 1
		next.UpdatedAt = now
		next.Nodes = append([]NodeEntry(nil), cur.Nodes...)
		entry.Epoch = next.Epoch
		next.History = appendHistory(cur.History, entry)
		if err := next.Validate(); err != nil {
			return err
		}
		if err := s.writeLocked(next); err != nil {
			return err
		}
		out = next
		return nil
	})
	return out, err
}
