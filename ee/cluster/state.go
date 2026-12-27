//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// StateFormat is the version of the cluster.json layout.
const StateFormat = 1

var (
	ErrNoCluster      = fmt.Errorf("cluster: cluster mode is off on this node: %w", os.ErrNotExist)
	ErrNotWriter      = errors.New("cluster: only the writer changes the cluster state")
	ErrForeignCluster = errors.New("cluster: state of another cluster")
	ErrSplitWriter    = errors.New("cluster: two writers claim the same epoch")
	// ErrWriterDropped: a newer state no longer lists this node, which is the
	// writer. Nothing is adopted and no marker is written.
	ErrWriterDropped = errors.New("cluster: a state that removes this writer was refused; the operator must check the cluster")
	// ErrRemovedMember: a newer state lists a node that was removed. Nothing is
	// adopted.
	ErrRemovedMember = errors.New("cluster: a state that lists a removed node was refused")
	// ErrNotMember: there is no cluster.json to change.
	ErrNotMember = errors.New("cluster: this node is not a member of a cluster")
	// ErrLeft: the folder left its cluster (the cluster/left marker exists).
	ErrLeft = errors.New("cluster: this node has left its cluster")
	// ErrHandover: HandoverFile exists, so a switchover holds the writer's
	// state frozen; Update and the join refuse.
	ErrHandover = errors.New("cluster: a switchover is running on this node; the cluster state is frozen until it ends")
)

// State is the cluster state: one small file every member holds a copy of,
// changed only by the writer.
type State struct {
	Format    int         `json:"format"`
	ClusterID string      `json:"cluster_id"`
	Epoch     uint64      `json:"epoch"`
	Revision  uint64      `json:"revision"`
	Writer    string      `json:"writer"`
	Nodes     []NodeEntry `json:"nodes"`
	UpdatedAt time.Time   `json:"updated_at"`
	// History says how each recent epoch's writer took over, oldest first
	// (history.go). A state written before histories has none; older readers
	// ignore the field, so StateFormat stays 1.
	History []EpochEntry `json:"history,omitempty"`
	// Removed names the nodes taken out of the cluster, oldest first
	// (removed.go). Older readers ignore the field, and an older writer drops
	// it; each node keeps what it knows.
	Removed []RemovedNode `json:"removed,omitempty"`
}

// NodeEntry is one member of the cluster.
type NodeEntry struct {
	ID          string    `json:"id"`
	Name        string    `json:"name"`
	Address     string    `json:"address,omitempty"`
	Serving     bool      `json:"serving"`
	Fingerprint string    `json:"fingerprint"`
	JoinedAt    time.Time `json:"joined_at"`
	Version     string    `json:"version,omitempty"`
	// NewCA says that the node goes on when the cluster gets another CA (ca.go):
	// its version said so when it joined or polled. An earlier one does not.
	NewCA bool `json:"new_ca,omitempty"`
}

var (
	namePattern = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	fpPattern   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// ValidName reports whether s is a node name.
func ValidName(s string) error {
	if !namePattern.MatchString(s) {
		// The error never repeats the input: it may be a token pasted into
		// the wrong variable, and errors reach the log.
		return errors.New("cluster: not a valid node name (lowercase letters, digits and dashes, 1-63 characters)")
	}
	return nil
}

// ValidAddress checks a host:port. The host is a bracketed IPv6 literal, or a
// hostname or IPv4 address of letters, digits, dots and dashes only; the port
// is 1 to 65535. Peers report addresses that enter the replicated state, so
// the check is strict. The error never repeats the input.
func ValidAddress(s string) error {
	bad := errors.New("cluster: not a valid host:port address")
	i := strings.LastIndex(s, ":")
	if i <= 0 {
		return bad
	}
	host, port := s[:i], s[i+1:]
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 || port != strconv.Itoa(n) {
		return bad
	}
	if strings.HasPrefix(host, "[") {
		if !strings.HasSuffix(host, "]") {
			return bad
		}
		ip, err := netip.ParseAddr(host[1 : len(host)-1])
		if err != nil || !ip.Is6() || ip.Zone() != "" {
			return bad
		}
		return nil
	}
	for i := 0; i < len(host); i++ {
		c := host[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return bad
		}
	}
	return nil
}

// Lists reports whether the state lists the node with this id and certificate
// fingerprint. It is the one membership test: Open and the adoption of a
// remote state both use it.
func (s State) Lists(id, fingerprint string) bool {
	e, ok := s.Node(id)
	return ok && e.Fingerprint == fingerprint
}

// maxEpoch bounds the epoch: a valid state has epoch + 2 < maxEpoch, so that
// neither a promotion's epoch + 1 nor a resume's epoch + 2 ever wraps.
const maxEpoch = 1 << 62

// Node returns the member with the given id.
func (s State) Node(id string) (NodeEntry, bool) {
	for _, n := range s.Nodes {
		if n.ID == id {
			return n, true
		}
	}
	return NodeEntry{}, false
}

// Find returns the member whose name or id is nameOrID.
func (s State) Find(nameOrID string) (NodeEntry, bool) {
	for _, n := range s.Nodes {
		if n.Name == nameOrID || n.ID == nameOrID {
			return n, true
		}
	}
	return NodeEntry{}, false
}

// ByFingerprint returns the member whose certificate has fingerprint fp.
func (s State) ByFingerprint(fp string) (NodeEntry, bool) {
	for _, n := range s.Nodes {
		if n.Fingerprint == fp {
			return n, true
		}
	}
	return NodeEntry{}, false
}

// Validate checks the state's invariants.
func (s State) Validate() error {
	if s.Format != StateFormat {
		return fmt.Errorf("cluster: unsupported state format %d", s.Format)
	}
	if !ids.ValidID(s.ClusterID) {
		return errors.New("cluster: state has no valid cluster id")
	}
	if s.Epoch < 1 {
		return errors.New("cluster: state epoch must be at least 1")
	}
	if s.Epoch >= maxEpoch-2 { // epoch + 2 < maxEpoch, written so it cannot wrap
		return errors.New("cluster: state epoch is out of range")
	}
	if err := s.validateHistory(); err != nil {
		return err
	}
	seenID, seenName, seenFP := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, n := range s.Nodes {
		if !ids.ValidID(n.ID) {
			return fmt.Errorf("cluster: node %q has an invalid id", n.Name)
		}
		if err := ValidName(n.Name); err != nil {
			return err
		}
		if !fpPattern.MatchString(n.Fingerprint) {
			return fmt.Errorf("cluster: node %q has an invalid fingerprint", n.Name)
		}
		if n.Address != "" {
			if err := ValidAddress(n.Address); err != nil {
				return err
			}
		}
		if seenID[n.ID] || seenName[n.Name] || seenFP[n.Fingerprint] {
			return fmt.Errorf("cluster: node %q duplicates an id, name or fingerprint", n.Name)
		}
		seenID[n.ID], seenName[n.Name], seenFP[n.Fingerprint] = true, true, true
	}
	if !seenID[s.Writer] {
		return errors.New("cluster: the writer is not a member")
	}
	return nil
}

// Adopt decides whether a remote state, received from member from, replaces
// the local one. It does not write anything.
//
// A higher epoch that lists a node the local state knows as removed is
// refused (ErrRemovedMember), whoever sends it: a member that has not heard of
// the removal still takes that node's word, and would pass it on.
//
// Known limit (accepted): a cluster trusts every member. Whoever holds a
// member's key (and the replicated CA key) can claim writership by
// sending epoch + 1 naming itself, and the other nodes adopt it. That is
// inherent to manual promotion without a quorum (a design non-goal); see also
// the residual noted on the join client. A forged state can even mark nodes as
// left; the operator recovers by removing the marker and re-joining.
func Adopt(local, remote State, from string) (bool, error) {
	if err := remote.Validate(); err != nil {
		return false, err
	}
	if remote.ClusterID != local.ClusterID {
		return false, ErrForeignCluster
	}
	switch {
	case remote.Epoch > local.Epoch:
		if n, ok := local.listsRemoved(remote); ok {
			return false, fmt.Errorf("%w: %s, at epoch %d; if that epoch's writer is a member, run there: sitebin cluster remove %s",
				ErrRemovedMember, n.Name, remote.Epoch, n.Name)
		}
		return true, nil
	case remote.Epoch < local.Epoch:
		return false, nil
	}
	if remote.Writer != local.Writer {
		return false, ErrSplitWriter
	}
	if from != remote.Writer {
		return false, nil
	}
	return remote.Revision > local.Revision, nil
}

// StateStore reads and writes this node's cluster.json.
type StateStore struct {
	// Now is the clock; time.Now when nil.
	Now func() time.Time
	dir string
	// stat checks the left marker and HandoverFile; os.Stat unless a test
	// injects a failure.
	stat func(string) (os.FileInfo, error)
	// writeLeft writes the left marker; writeDurable unless a test injects a failure.
	writeLeft func(path string, data []byte) error
	// self, when set, makes Offer decide removal: see offer.
	self *selfRef
	// onStored, when set, is called with every state Update, Offer, Promote
	// or BumpEpoch wrote durably, under the node lock: it must not take that
	// lock.
	onStored func(State)
	// reads counts the reads of the file, for tests.
	reads atomic.Int64
}

// selfRef names the node this store belongs to.
type selfRef struct{ id, fingerprint string }

// NewStateStore returns a store for the data directory.
func NewStateStore(dataDir string) *StateStore {
	return &StateStore{Now: time.Now, dir: dataDir, stat: os.Stat}
}

func (s *StateStore) path() string { return filepath.Join(s.dir, filepath.FromSlash(StateFile)) }

func (s *StateStore) now() time.Time {
	if s.Now == nil {
		return time.Now()
	}
	return s.Now()
}

func encodeState(st State) ([]byte, error) {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

func (s *StateStore) read() (State, error) {
	s.reads.Add(1)
	b, err := readFile(s.path()) // unlocked: rides out a writer's rename on Windows
	if errors.Is(err, os.ErrNotExist) {
		return State{}, ErrNoCluster
	}
	if err != nil {
		return State{}, err
	}
	var st State
	if err := json.Unmarshal(b, &st); err != nil {
		return State{}, fmt.Errorf("cluster: %s is not valid: %w", StateFile, err)
	}
	if err := st.Validate(); err != nil {
		return State{}, err
	}
	return st, nil
}

// Current reads the state from disk, every time: a same-size write by another
// process must never go unseen. ErrNoCluster when there is none.
func (s *StateStore) Current() (State, error) { return s.read() }

// statFn is the store's stat: os.Stat unless a test injects a failure.
func (s *StateStore) statFn() func(string) (os.FileInfo, error) {
	if s.stat == nil {
		return os.Stat
	}
	return s.stat
}

// readMember reads the state for a change: no file is ErrNotMember and the
// left marker is ErrLeft. Callers hold the node lock.
func (s *StateStore) readMember() (State, error) {
	switch _, err := s.statFn()(filepath.Join(s.dir, filepath.FromSlash(LeftFile))); {
	case err == nil:
		return State{}, ErrLeft
	case !errors.Is(err, fs.ErrNotExist):
		// Unknown is not "has not left": never write on an error.
		return State{}, fmt.Errorf("cluster: cannot check the left marker: %w", err)
	}
	st, err := s.read()
	if errors.Is(err, ErrNoCluster) {
		return State{}, ErrNotMember
	}
	return st, err
}

// Update lets the writer change the state: fn edits a copy, the result is
// validated, the revision is bumped and the file written durably. Nothing is
// written when fn or validation fails. While HandoverFile exists it answers
// ErrHandover before fn runs.
func (s *StateStore) Update(self string, fn func(*State) error) (State, error) {
	var out State
	err := withNodeLock(s.dir, func() error {
		var err error
		out, err = s.updateLocked(self, fn)
		return err
	})
	return out, err
}

// updateLocked is Update for a caller that already holds the node lock (the
// join's), with the same refusal during a handover.
func (s *StateStore) updateLocked(self string, fn func(*State) error) (State, error) {
	st, err := s.readMember()
	if err != nil {
		return State{}, err
	}
	switch running, err := s.handoverRunning(); {
	case err != nil:
		return State{}, err
	case running:
		return State{}, ErrHandover
	}
	if st.Writer != self {
		return State{}, ErrNotWriter
	}
	next := st
	next.Nodes = append([]NodeEntry(nil), st.Nodes...)
	if err := fn(&next); err != nil {
		return State{}, err
	}
	if err := next.Validate(); err != nil {
		return State{}, err
	}
	next.Revision = st.Revision + 1
	next.UpdatedAt = s.now()
	// fn may have noted what it removed, with more than gone can tell (Remove).
	next.Removed = keepRemoved(next, next.Removed, st.Removed, st.gone(next, next.UpdatedAt))
	if err := s.writeLocked(next); err != nil {
		return State{}, err
	}
	return next, nil
}

// handoverRunning reports whether HandoverFile exists: a switchover holds
// the state frozen. An error is not "no switchover"; the caller never writes
// on it.
func (s *StateStore) handoverRunning() (bool, error) {
	switch _, err := s.statFn()(abs(s.dir, HandoverFile)); {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("cluster: cannot check for a running switchover: %w", err)
	}
}

// HandoverRecorded reports whether a switchover's record (HandoverFile) is
// in the data folder dataDir: while it is, the state refuses every change.
// An error is not "no record".
func HandoverRecorded(dataDir string) (bool, error) {
	return NewStateStore(dataDir).handoverRunning()
}

// writeLocked writes a validated state durably and hands it to onStored.
// Callers hold the node lock.
func (s *StateStore) writeLocked(st State) error {
	b, err := encodeState(st)
	if err != nil {
		return err
	}
	if err := writeDurable(s.path(), b); err != nil {
		return err
	}
	s.stored(st)
	return nil
}

// stored hands a state just written to onStored.
func (s *StateStore) stored(st State) {
	if s.onStored != nil {
		s.onStored(st)
	}
}

// Offer adopts remote (received from member from) when Adopt says so, writing
// it as received, without a revision bump, with the removed nodes this node
// knows of added.
func (s *StateStore) Offer(remote State, from string) (bool, error) {
	adopted, _, err := s.offer(remote, from)
	return adopted, err
}

// offer is Offer for a store that knows its node (self set). A state that no
// longer lists the node (id and fingerprint) is a removal, decided inside the
// same lock hold: the left marker is written BEFORE the state, and when that
// fails nothing is adopted, so the next round retries. A crash in between
// leaves a marker and an old state, never a state without the node and no
// marker.
func (s *StateStore) offer(remote State, from string) (adopted, removed bool, err error) {
	err = withNodeLock(s.dir, func() error {
		local, err := s.readMember()
		if err != nil {
			return err
		}
		// A state polled from a node this node no longer lists (it was
		// removed in the same round) is not adopted.
		if _, ok := local.Node(from); !ok {
			return nil
		}
		ok, err := Adopt(local, remote, from)
		if err != nil || !ok {
			return err
		}
		known := [][]RemovedNode{local.Removed, remote.Removed}
		if remote.Epoch == local.Epoch {
			// A writer that keeps no list of them took these out.
			known = append(known, local.gone(remote, s.now()))
		}
		remote.Removed = keepRemoved(remote, known...)
		b, err := encodeState(remote)
		if err != nil {
			return err
		}
		if s.self != nil && !remote.Lists(s.self.id, s.self.fingerprint) {
			// The writer never removes itself on another node's word: only
			// a forged state (made with a member's key) can say so,
			// and a left marker would send the operator to empty a folder
			// that holds the cluster's data.
			if local.Writer == s.self.id {
				return ErrWriterDropped
			}
			write := s.writeLeft
			if write == nil {
				write = writeDurable
			}
			name := ""
			if e, ok := local.Node(s.self.id); ok {
				name = e.Name
			}
			marker, err := encodeLeft(LeftMarker{ClusterID: local.ClusterID, NodeID: s.self.id, Name: name, LeftAt: s.now()})
			if err != nil {
				return err
			}
			if err := write(filepath.Join(s.dir, filepath.FromSlash(LeftFile)), marker); err != nil {
				return fmt.Errorf("cluster: cannot write the left marker: %w", err)
			}
			removed = true
		}
		if err := writeDurable(s.path(), b); err != nil {
			return err
		}
		s.stored(remote)
		adopted = true
		return nil
	})
	return adopted, removed, err
}
