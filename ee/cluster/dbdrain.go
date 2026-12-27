//go:build ee

package cluster

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"
)

// Letting a database's streams to the followers run out before it stops: a
// stream that is cut while bytes are under way costs the replica the last
// transactions.

// drainStandstill is how long a drained stream may stand still before the
// drain gives it up, while it is the follower's turn.
const drainStandstill = 5 * time.Second

// NotDrainedError is a drain's answer when streams did not end by themselves.
type NotDrainedError struct {
	Nodes []NodeEntry // the followers they led to, each once, by name
}

func (e *NotDrainedError) Error() string {
	names := make([]string, len(e.Nodes))
	for i, n := range e.Nodes {
		names[i] = n.Name
	}
	return "cluster: the database's stream did not run out to " + strings.Join(names, ", ")
}

// DrainDatabaseStreams refuses new replication streams from the service's
// database, as stopped, from its return until OpenDatabaseStreams, for
// DatabaseRefusal at most, and lets those there are run out. The caller then
// has the database end them, and calls wait: it returns nil once each of them
// ended by itself, that is, the database ended it, and the follower read
// every byte up to there, ended its side in turn and closed. A stream is cut
// when nothing moves on it for 5 seconds while something is under way to the
// follower, its database's end included, and so is every stream left when ctx
// ends; wait then returns a *NotDrainedError, as it does when a stream broke,
// also by a follower that went before it had read everything. No drained
// stream is left when it returns.
//
// A stream with nothing under way waits for its database. That is no
// standstill, and only ctx bounds it.
//
// What it cannot see: bytes the follower's kernel took and its process did
// not read yet do not move.
func (n *Node) DrainDatabaseStreams(site, service string) (wait func(ctx context.Context) error) {
	h := &n.streams
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shutLocked(site, service, StreamReplication)
	var left []*databaseStream
	for s := range h.open {
		switch {
		case !s.serves(site, service, StreamReplication):
		case s.begun:
			left = append(left, s)
		default: // carried nothing yet
			h.endLocked(s, refusedStopped)
		}
	}
	standstill, clock := cmp.Or(h.standstill, drainStandstill), h.clockLocked()
	return func(ctx context.Context) error { return h.drain(ctx, left, standstill, clock) }
}

// HasDatabaseStream reports whether a follower's replica is connected to the
// service's database through this node. After DrainDatabaseStreams no other one
// comes.
func (n *Node) HasDatabaseStream(site, service string) bool {
	h := &n.streams
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.open {
		if s.begun && s.end == nil && s.serves(site, service, StreamReplication) {
			return true
		}
	}
	return false
}

// followersTurn reports whether something is under way to the follower, or the
// database ended the stream.
func (s *databaseStream) followersTurn() bool {
	return s.passed.Load() || s.holds.Load() || unsentBytes(s.raw) > 0
}

// drain waits until each of the streams ended, and cuts one that stands
// still, and all that are left when ctx ends.
func (h *databaseStreams) drain(ctx context.Context, left []*databaseStream, standstill time.Duration, clock func() time.Time) error {
	tick := time.NewTicker(lookEvery(standstill))
	defer tick.Stop()
	still := make([]*stillness, len(left))
	for i, s := range left {
		still[i] = newStillness(s, clock)
	}
	var failed []NodeEntry
	for i, s := range left {
		for waiting := true; waiting; {
			select {
			case <-s.done:
				waiting = false
			case <-ctx.Done():
				for _, s := range left[i:] {
					h.cutStream(s)
				}
				<-s.done
				waiting = false
			case <-tick.C:
				for j := i; j < len(left); j++ {
					switch {
					case !left[j].followersTurn():
						still[j] = newStillness(left[j], clock) // its time begins later
					case still[j].lasts() >= standstill:
						h.cutStream(left[j])
					}
				}
			}
		}
		if !s.clean && !slices.ContainsFunc(failed, func(n NodeEntry) bool { return n.ID == s.peer.ID }) {
			failed = append(failed, s.peer)
		}
	}
	if failed == nil {
		return nil
	}
	slices.SortFunc(failed, func(a, b NodeEntry) int { return strings.Compare(a.Name, b.Name) })
	return &NotDrainedError{failed}
}
