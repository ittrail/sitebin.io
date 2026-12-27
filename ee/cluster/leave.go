//go:build ee

package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/store"
)

// LeavePath is the route a follower asks the writer to remove it on, behind
// the peer gate.
const LeavePath = "/cluster/v1/leave"

// maxLeaveBody caps the leave request body; the request carries none.
const maxLeaveBody = 16 << 10

var (
	ErrWriterCannotLeave = errors.New("cluster: the writer cannot leave while other nodes are members; remove them first (sitebin cluster remove <node>)")
	ErrIsWriter          = errors.New("cluster: that node is the writer")
	ErrUnknownNode       = errors.New("cluster: no such node")
)

// LeaveOptions tune Leave.
type LeaveOptions struct {
	// Force leaves without asking the writer (it is gone); the writer keeps
	// listing the node until it is removed there.
	Force bool
	// DeleteCopies leaves although this node has copies of databases that wait
	// for a decision, or are kept for a reason. Everything the node keeps of the
	// databases is deleted with it. Force does not say that.
	DeleteCopies bool
	// RemoveReplicas removes the containers of the node's database replicas from
	// its Docker Engine; nil leaves them.
	RemoveReplicas func(ctx context.Context, node string) error
}

// removeReplicas runs RemoveReplicas.
func (lo LeaveOptions) removeReplicas(ctx context.Context, node string) error {
	if lo.RemoveReplicas == nil {
		return nil
	}
	return lo.RemoveReplicas(ctx, node)
}

// LeaveResult says what a leave did.
type LeaveResult struct {
	ClusterOff bool   // a one-node writer turned cluster mode off
	Node       string // the id the node had
	// ReplicasLeft says why containers of database replicas may still be on the
	// node's Engine: ErrContainersOff when nobody looked, and only where the node
	// had replicas. The node left all the same.
	ReplicasLeft error
	// NotHere are the databases, as "<site>/<folder>", that are not completely in the
	// files of their sites in this folder, sorted.
	NotHere []string
	// Unkept says why NotHere may lack one, or a project may start with an empty
	// database all the same. The node left all the same.
	Unkept error
}

// ErrContainersOff: the command runs without containers, so it knows no Engine
// to ask for the replicas of a node.
var ErrContainersOff = errors.New("containers are off here (SITEBIN_CONTAINERS), so nobody looked for the containers of this node's database replicas")

// LeftMarker is what cluster/left holds: the folder left its cluster (or was
// removed from it) and never runs as a node again.
type LeftMarker struct {
	ClusterID string    `json:"cluster_id"`
	NodeID    string    `json:"node_id"`
	Name      string    `json:"name"`
	LeftAt    time.Time `json:"left_at"`
	// NotHere is LeaveResult.NotHere, of a node that left by the command.
	NotHere []string `json:"databases_not_here,omitempty"`
}

func encodeLeft(m LeftMarker) ([]byte, error) {
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}

// ReadLeft reads the folder's left marker.
func ReadLeft(dataDir string) (LeftMarker, error) {
	b, err := os.ReadFile(abs(dataDir, LeftFile))
	if err != nil {
		return LeftMarker{}, err
	}
	var m LeftMarker
	if err := json.Unmarshal(b, &m); err != nil {
		return LeftMarker{}, errors.New("cluster: the left marker is not valid")
	}
	return m, nil
}

// removeClusterFiles deletes cluster.json, the CA and the node folder, and
// keeps cluster/id. Callers hold the node lock.
func removeClusterFiles(dataDir string) error {
	err := retryTransient(func() error {
		if err := os.Remove(abs(dataDir, StateFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, d := range []string{"cluster/ca", NodeDir} {
		if err := removeFolder(abs(dataDir, d)); err != nil {
			return err
		}
	}
	// Make the removals durable: a ClusterOff must not come back after a
	// power loss. cluster.json, ca/ and node/ are all entries of cluster/.
	return syncDir(abs(dataDir, "cluster"))
}

// removeFolder removes a folder with all it holds. A node that runs on it may
// write another file while the folder is emptied, until it has seen that it
// left: the removal is repeated for up to a second.
func removeFolder(path string) error {
	for deadline := time.Now().Add(time.Second); ; time.Sleep(5 * time.Millisecond) {
		err := retryTransient(func() error { return os.RemoveAll(path) })
		if !errors.Is(err, fs.ErrExist) || time.Now().After(deadline) { // ErrExist: it is not empty
			return err
		}
	}
}

// Leave takes this folder out of its cluster. The last node (the writer with
// no other member) turns cluster mode off and keeps its cluster id; a writer
// with members is refused. A follower asks the writer to remove it (unless
// Force) and then writes the left marker BEFORE it removes its cluster files,
// so a crash in between leaves a folder that run refuses. On such a folder, and on
// that of a node the writer removed, Leave does what is left to do; ErrLeft says
// that nothing is.
//
// The databases that only a replica had are not in the folder afterwards. An empty
// file keeps the place of each, so that no project starts with an empty one.
//
// Once nothing refuses it any more, the servers of its database replicas go, before
// the files they run on. The running node may start one again until its replicas'
// records are gone, so they go a second time after that.
func Leave(ctx context.Context, dataDir string, o Options, lo LeaveOptions) (LeaveResult, error) {
	states := NewStateStore(dataDir)
	if has, err := fileExists(abs(dataDir, LeftFile)); err != nil {
		return LeaveResult{}, err
	} else if has {
		return leaveAgain(ctx, dataDir, o, lo)
	}
	st, err := states.Current()
	if err != nil {
		return LeaveResult{}, err // ErrNoCluster when there is none
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return LeaveResult{}, err
	}
	if st.Writer == id.NodeID {
		may := func() error {
			cur, err := states.readMember()
			if err != nil {
				return err
			}
			if len(cur.Nodes) > 1 {
				return ErrWriterCannotLeave
			}
			return refuseWaitingCopies(ctx, dataDir, o, lo, nobodyElse)
		}
		err := withNodeLock(dataDir, may)
		var res LeaveResult
		if err == nil {
			res, err = lo.clear(ctx, dataDir, id.NodeID, may, nil)
		}
		if errors.Is(err, ErrNotMember) {
			err = ErrNoCluster
		}
		if err != nil {
			return LeaveResult{}, err
		}
		res.ClusterOff = true
		return res, nil
	}

	writer := askWriter
	if lo.Force {
		writer = cannotAsk
	}
	if err := refuseWaitingCopies(ctx, dataDir, o, lo, writer); err != nil {
		return LeaveResult{}, err
	}
	if !lo.Force {
		if err := askWriterToRemoveUs(ctx, dataDir, o, st); err != nil {
			return LeaveResult{}, err
		}
	}
	now := time.Now
	if o.Now != nil {
		now = o.Now
	}
	return lo.mark(ctx, dataDir, LeftMarker{ClusterID: st.ClusterID, NodeID: id.NodeID, Name: id.Name, LeftAt: now()})
}

// leaveAgain is Leave on a folder with the left marker.
func leaveAgain(ctx context.Context, dataDir string, o Options, lo LeaveOptions) (LeaveResult, error) {
	if left, err := clusterFilesLeft(dataDir); err != nil {
		return LeaveResult{}, err
	} else if !left {
		return LeaveResult{}, ErrLeft
	}
	m, err := ReadLeft(dataDir)
	if err != nil || m.NodeID == "" {
		id, ierr := LoadIdentity(dataDir)
		if ierr != nil {
			return LeaveResult{}, fmt.Errorf("which node this folder belonged to cannot be told: %w", errors.Join(err, ierr))
		}
		now := time.Now
		if o.Now != nil {
			now = o.Now
		}
		m = LeftMarker{ClusterID: id.ClusterID, NodeID: id.NodeID, Name: id.Name, LeftAt: now()}
	}
	// The writer does not answer a node it does not know.
	if err := refuseWaitingCopies(ctx, dataDir, o, lo, cannotAsk); err != nil {
		return LeaveResult{}, err
	}
	return lo.mark(ctx, dataDir, m)
}

// clusterFilesLeft reports whether something is there that removeClusterFiles
// removes.
func clusterFilesLeft(dataDir string) (bool, error) {
	for _, f := range []string{StateFile, "cluster/ca", NodeDir} {
		if has, err := fileExists(abs(dataDir, f)); has || err != nil {
			return has, err
		}
	}
	return false, nil
}

// mark is clear for a follower, whose folder no node runs on from then on. The
// marker may exist already (a running node adopted the writer's answer first);
// writing it again is harmless.
func (lo LeaveOptions) mark(ctx context.Context, dataDir string, m LeftMarker) (LeaveResult, error) {
	return lo.clear(ctx, dataDir, m.NodeID, nil, func(notHere []string) error {
		m.NotHere = slices.Compact(slices.Sorted(slices.Values(append(notHere, m.NotHere...))))
		b, err := encodeLeft(m)
		if err != nil {
			return err
		}
		return writeDurable(abs(dataDir, LeftFile), b)
	})
}

// clear takes what the cluster has in the folder, and the node's replicas on the
// Engine, away. may is asked once more under the node's lock, before anything
// changes, and mark is told the databases that are not in the folder, before any
// file goes; both can be nil.
//
// The Engine is asked without the lock. The running node may start a replica again,
// or bring a site's files up to date, until it finds out: both are done twice.
func (lo LeaveOptions) clear(ctx context.Context, dataDir, node string, may func() error, mark func(notHere []string) error) (LeaveResult, error) {
	res := LeaveResult{Node: node}
	all, err := dbreplica.List(dataDir)
	had := len(all) > 0 || err != nil
	_ = lo.removeReplicas(ctx, node)
	var places []place
	err = withNodeLock(dataDir, func() error {
		if may != nil {
			if err := may(); err != nil {
				return err
			}
		}
		var err error
		if places, res.Unkept, err = keepPlaces(dataDir); err != nil {
			return fmt.Errorf("the list of the databases that are not in this folder (%s) cannot be kept, so nothing is removed: %w", dbreplica.NotHereDir, err)
		}
		for _, p := range places {
			res.NotHere = append(res.NotHere, p.site+"/"+p.folder)
		}
		if mark != nil {
			if err := mark(res.NotHere); err != nil {
				return err
			}
		}
		return removeClusterFiles(dataDir)
	})
	if err != nil {
		return LeaveResult{}, err
	}
	for _, p := range places {
		if _, err := p.keep(dataDir); err != nil && res.Unkept == nil {
			res.Unkept = err
		}
	}
	if err := lo.removeReplicas(ctx, node); had || !errors.Is(err, ErrContainersOff) {
		res.ReplicasLeft = err
	}
	return res, nil
}

// place is where a site's files have a database.
type place struct{ site, folder string }

// keep puts the empty file into a place where nothing is, so that no project makes
// a new database there. kept is whether it stands there.
func (p place) keep(dataDir string) (kept bool, err error) {
	kept, err = store.ReserveVolumeAt(dataDir, p.site, p.folder)
	if err != nil {
		err = fmt.Errorf("the place of the database %s/%s cannot be kept: %w", p.site, p.folder, err)
	}
	return kept, err
}

// notInFiles are the databases that are not completely in the files of their sites
// here, as their records say; unsure are those whose record cannot be read.
func notInFiles(dataDir string) (places, unsure []place, err error) {
	all, err := dbreplica.List(dataDir)
	for _, site := range slices.Sorted(maps.Keys(all)) {
		for _, r := range all[site].Records {
			if r.Exclude || lacksFiles(r) {
				places = append(places, place{site, r.Folder})
			}
		}
		for _, folder := range all[site].Unreadable {
			unsure = append(unsure, place{site, folder})
		}
	}
	return places, unsure, err
}

// refuseMissingSites refuses to leave while a site is missing, and was not
// deleted, whose database's place keepPlaces has to keep. It comes before the
// writer is told. What cannot be read is keepPlaces' to say.
func refuseMissingSites(dataDir string) error {
	places, unsure, _ := notInFiles(dataDir)
	sites := map[string]bool{}
	for _, p := range append(places, unsure...) {
		sites[p.site] = true
	}
	listed, _ := dbreplica.ListNotHere(dataDir)
	for site := range listed {
		sites[site] = true
	}
	for _, site := range slices.Sorted(maps.Keys(sites)) {
		if _, err := os.Lstat(abs(dataDir, "sites/"+site)); !errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err := store.CheckDeleted(dataDir, site); err != nil {
			return fmt.Errorf("leaving keeps the places of the databases that do not stay on this node, and cannot: %w", err)
		}
	}
	return nil
}

// keepPlaces keeps the places of notInFiles and answers which databases are not in
// the folder. One whose record cannot be read is not when nothing is there. A site
// that is gone, or runs no containers, has none.
//
// Each is put on the list of dbreplica.NotHereDir before its place is kept, so a
// later cluster of this folder knows what the empty file stands for. The list of a
// leave that was cut short counts as well: the records may be partly gone by now.
// unkept is why the answer may lack a database. err is that the list cannot be
// read or written, or that a site is missing and was not deleted, and then nothing
// may be removed.
func keepPlaces(dataDir string) (notHere []place, unkept, err error) {
	places, unsure, rerr := notInFiles(dataDir)
	listed, err := dbreplica.ListNotHere(dataDir)
	if err != nil {
		return nil, nil, err
	}
	all := append(slices.Clip(places), unsure...)
	for _, site := range slices.Sorted(maps.Keys(listed)) {
		for _, folder := range listed[site] {
			if p := (place{site, folder}); !slices.Contains(all, p) {
				all = append(all, p)
			}
		}
	}
	errs := []error{rerr}
	for i, p := range all {
		if err := dbreplica.NoteNotHere(dataDir, p.site, p.folder); err != nil {
			return nil, nil, err
		}
		kept, err := p.keep(dataDir)
		gone := errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrNotContainerSite)
		if errors.Is(err, store.ErrNotFound) {
			if lost := store.CheckDeleted(dataDir, p.site); lost != nil {
				return nil, nil, lost
			}
		}
		if gone || !kept && err == nil {
			if err := dbreplica.DropNotHere(dataDir, p.site, p.folder); err != nil {
				return nil, nil, err
			}
		}
		if gone {
			continue
		}
		errs = append(errs, err)
		if kept || err != nil || i < len(places) {
			notHere = append(notHere, p)
		}
	}
	return notHere, errors.Join(errs...), nil
}

// writersWord is what a node that leaves can hear from the writer of a database.
type writersWord int

const (
	askWriter  writersWord = iota
	cannotAsk              // it is gone, or does not know this node any more
	nobodyElse             // this node is the last one
)

// refuseWaitingCopies refuses to leave while the node has copies of databases that
// somebody has to decide about, or a replica that may be all there is of a
// database, unless the operator said that they may go. A writer that can be asked
// says whether it has the databases of those replicas. Whatever the operator said,
// it refuses while the sites are missing (refuseMissingSites).
func refuseWaitingCopies(ctx context.Context, dataDir string, o Options, lo LeaveOptions, writer writersWord) error {
	if err := refuseMissingSites(dataDir); err != nil {
		return err
	}
	if lo.DeleteCopies {
		return nil
	}
	copies, err := listKeptCopies(dataDir)
	if err != nil {
		return fmt.Errorf("the copies of databases that are out of use on this node cannot all be listed, and leaving deletes them: %w; "+
			"repair that, or leave with --delete-copies", err)
	}
	copies = slices.DeleteFunc(copies, func(c KeptCopy) bool { return !c.Waits && c.Stays == "" })
	unknown, err := listUnknownCopies(dataDir)
	if err != nil {
		return fmt.Errorf("what lies beside the copies of databases on this node cannot all be listed, and leaving deletes it: %w; "+
			"repair that, or leave with --delete-copies", err)
	}
	only, err := onlyReplicas(dataDir)
	if err != nil {
		return fmt.Errorf("the replicas of databases on this node cannot all be read, and leaving deletes them: %w; "+
			"repair that, or leave with --delete-copies", err)
	}
	if writer == askWriter && len(only) > 0 {
		only = lackedByWriter(ctx, dataDir, o, only)
	}
	if len(copies)+len(unknown)+len(only) == 0 {
		return nil
	}
	var b strings.Builder
	b.WriteString("leaving deletes copies of databases on this node that may hold what no other copy has:\n")
	what := "this node has a complete copy of this database that is not in the site's files, and the writer did not say that it has the database"
	if writer == nobodyElse {
		what = "this node has the only complete copy of this database, and it is not in the site's files"
	}
	for _, d := range only {
		fmt.Fprintf(&b, "  %s: %s, service %s: %s\n", d.site, oneLine(d.folder), oneLine(d.service), what)
	}
	for _, c := range copies {
		fmt.Fprintf(&b, "  %s\n", c.line(time.Now()))
	}
	for _, name := range unknown {
		fmt.Fprintf(&b, "  %s: a name Sitebin does not know\n", name)
	}
	b.WriteString("Decide about them first, or leave with --delete-copies; --force alone does not delete them")
	return errors.New(b.String())
}

// onlyReplica is a replica of a database that the site's files do not have.
type onlyReplica struct{ site, folder, service string }

// onlyReplicas lists the complete replicas on this node of databases that are
// not in the site's files here. One whose record cannot be read counts, whatever
// copy lies beside it.
func onlyReplicas(dataDir string) ([]onlyReplica, error) {
	sites, err := dbreplica.List(dataDir)
	if sites == nil {
		return nil, err
	}
	var out []onlyReplica
	for _, site := range slices.Sorted(maps.Keys(sites)) {
		for _, r := range sites[site].Records {
			if r.Data == "" || r.Use != dbreplica.UseReplica && r.Files {
				continue
			}
			copies, err := dbreplica.ListCopies(dataDir, site, r.Folder)
			if err != nil {
				return nil, err
			}
			if slices.Contains(copies, r.Data) {
				out = append(out, onlyReplica{site, r.Folder, r.Service})
			}
		}
		if sites[site].Err == nil {
			continue
		}
		held, err := dbreplica.Held(dataDir, site)
		if err != nil {
			return nil, err
		}
		for _, h := range held {
			if h.Reason != dbreplica.ReasonUnreadable {
				continue
			}
			copies, err := dbreplica.ListCopies(dataDir, site, h.Folder)
			if err != nil {
				return nil, err
			}
			if len(copies) > 0 {
				out = append(out, onlyReplica{site, h.Folder, "unknown"})
			}
		}
	}
	return out, nil
}

// lackedByWriter is those of the replicas whose database the writer does not say
// that it has.
func lackedByWriter(ctx context.Context, dataDir string, o Options, only []onlyReplica) []onlyReplica {
	n, err := Open(dataDir, Config{}, o)
	if err != nil {
		return only
	}
	var lacked []onlyReplica
	for i, d := range only {
		a, err := n.askWriterLacks(ctx, d.site)
		// A writer that cannot be reached is not tried for each database again.
		var unreachable *url.Error
		if errors.As(err, &unreachable) {
			return append(lacked, only[i:]...)
		}
		if err != nil || a.lacks {
			lacked = append(lacked, d)
		}
	}
	return lacked
}

func askWriterToRemoveUs(ctx context.Context, dataDir string, o Options, st State) error {
	n, err := Open(dataDir, Config{}, o)
	if err != nil {
		return err
	}
	w, ok := st.Node(st.Writer)
	if !ok || w.Address == "" {
		return ErrNoAddress
	}
	ctx, cancel := context.WithTimeout(ctx, n.o.PeerTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, NodeURL(w.ID, LeavePath), bytes.NewReader(nil))
	if err != nil {
		return err
	}
	resp, err := n.cli.Do(req)
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return decodePeerError(resp)
	}
	resp.Body.Close()
	return nil
}

// handleLeave removes the calling member from the state; only the writer
// answers, and it never removes itself. While a switchover holds the state
// it answers 409 SWITCHING, and the member stays.
func (n *Node) handleLeave(w http.ResponseWriter, r *http.Request) {
	peer, ok := PeerFrom(r.Context())
	if !ok {
		n.refuse(w, r, http.StatusUnauthorized, "CERTIFICATE_REQUIRED", "a cluster member certificate is required")
		return
	}
	if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxLeaveBody)); err != nil {
		n.refuse(w, r, http.StatusRequestEntityTooLarge, "BAD_REQUEST", "the leave request is too large")
		return
	}
	st, err := n.store.Current()
	if err != nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	if st.Writer != n.id.NodeID {
		n.refuse(w, r, http.StatusConflict, "NOT_WRITER", "only the writer removes a member")
		return
	}
	if peer.ID == n.id.NodeID {
		n.refuse(w, r, http.StatusConflict, "WRITER_CANNOT_LEAVE", "the writer cannot leave while other nodes are members")
		return
	}
	next, err := n.store.Update(n.id.NodeID, func(s *State) error {
		for i := range s.Nodes {
			if s.Nodes[i].ID == peer.ID {
				s.Nodes = append(s.Nodes[:i:i], s.Nodes[i+1:]...)
				return nil
			}
		}
		return ErrNotMember
	})
	switch {
	case errors.Is(err, ErrNotWriter):
		n.refuse(w, r, http.StatusConflict, "NOT_WRITER", "only the writer removes a member")
		return
	case errors.Is(err, ErrHandover):
		// The state is frozen while a switchover runs.
		n.refuse(w, r, http.StatusConflict, codeSwitching, "a switchover is running on the writer; leave again once it has ended")
		return
	case errors.Is(err, ErrNotMember):
		n.refuse(w, r, http.StatusForbidden, "NOT_A_MEMBER", "this certificate is not listed in the cluster state")
		return
	case err != nil:
		n.o.Logger.Error("cluster leave: cannot remove a member", "peer", peer.Name, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "the member could not be removed")
		return
	}
	n.o.Logger.Info("cluster member left", "node", peer.Name)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]State{"state": next})
}

// Remove lets the writer take a member out of the state by name or id. The
// removed node learns of it from the writer's refusals and from the state it
// no longer adopts (see Node.removed).
func Remove(dataDir, nameOrID string) (NodeEntry, error) {
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return NodeEntry{}, err
	}
	var gone NodeEntry
	_, err = NewStateStore(dataDir).Update(id.NodeID, func(s *State) error {
		e, ok := s.Find(nameOrID)
		if !ok {
			return ErrUnknownNode
		}
		if e.ID == id.NodeID {
			return ErrIsWriter
		}
		ca, err := LoadCA(dataDir)
		if err != nil {
			return fmt.Errorf("the cluster's CA cannot be read, so nobody could tell later that it has to be replaced: %w", err)
		}
		gone = e
		s.Removed = append(slices.Clip(s.Removed), RemovedNode{ID: e.ID, Fingerprint: e.Fingerprint,
			RemovedAt: time.Now().UTC(), CA: pki.Fingerprint(ca.Cert)})
		for i := range s.Nodes {
			if s.Nodes[i].ID == e.ID {
				s.Nodes = append(s.Nodes[:i:i], s.Nodes[i+1:]...)
				break
			}
		}
		return nil
	})
	if errors.Is(err, ErrNotMember) {
		err = ErrNoCluster
	}
	if err != nil {
		return NodeEntry{}, err
	}
	return gone, nil
}
