//go:build ee

package cluster

import (
	"context"
	"errors"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// The switch request file: `sitebin cluster switch` runs in
// another process than the server, so it writes SwitchRequestFile under the
// node lock, and the server's watcher, on the writer, takes it and runs the
// switch, writing every step and the outcome to SwitchResultFile, which the
// CLI reads and removes.

// SwitchRequest is SwitchRequestFile's shape: the switch's id, the target
// (a member's name or id), the options, and when the CLI wrote it.
type SwitchRequest struct {
	ID     string    `json:"id"`
	Target string    `json:"target"`
	Serve  bool      `json:"serve,omitempty"`
	Force  bool      `json:"force,omitempty"`
	At     time.Time `json:"at"`
}

// runSwitchWatch looks for a switch request every switchWatchEvery until
// ctx ends. It runs on the writer only.
func (n *Node) runSwitchWatch(ctx context.Context) {
	t := time.NewTicker(switchWatchEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.takeSwitchRequest()
		}
	}
}

// takeSwitchRequest reads and removes the request under one hold of the
// node lock, released before the switch starts (never nested), and
// handles it (handleSwitchRequest).
func (n *Node) takeSwitchRequest() {
	var req SwitchRequest
	took, bad, err := takeMarkerInto(n.dir, SwitchRequestFile, &req)
	n.handleSwitchRequest(req, took, bad, err)
}

// handleSwitchRequest acts on what takeMarkerInto answered. A request that
// cannot be read stays and is read again. One that was taken but does not
// parse, or whose removal may not be durable, never runs: it is logged and,
// when its id can be read, answered as refused, so the CLI does not wait
// for a result that never comes. One whose id is not an id is dropped, and
// one older than requestMaxAge is dropped with a log line: a request written
// while the server was down must not run hours later. A switch its checks
// refuse is written as the result at step refused.
func (n *Node) handleSwitchRequest(req SwitchRequest, took bool, bad, err error) {
	switch {
	case !took && err != nil:
		n.o.Logger.Warn("cluster: the switch request cannot be read; it is read again", "error", err)
		return
	case !took:
		return
	case bad != nil:
		n.o.Logger.Warn("cluster: a switch request that does not parse is removed", "error", bad)
		n.refuseSwitchRequest(req.ID, "the switch request does not parse: "+bad.Error())
		return
	case err != nil:
		n.o.Logger.Warn("cluster: a switch request was removed, but its removal may not be durable; it does not run", "error", err)
		n.refuseSwitchRequest(req.ID, "the switch request's removal may not be durable: "+err.Error()+"; ask again")
		return
	}
	if !ids.ValidID(req.ID) {
		n.o.Logger.Warn("cluster: a switch request without a valid id is dropped")
		return
	}
	if n.o.Now().Sub(req.At) > requestMaxAge {
		n.o.Logger.Warn("cluster: a switch request from " + req.At.UTC().Format(time.RFC3339) + " is older than 10 minutes; dropped")
		return
	}
	n.o.Logger.Info("cluster: a switch request to " + req.Target + " is taken")
	if _, err := n.startSwitch(req.ID, req.Target, SwitchOptions{Serve: req.Serve, Force: req.Force}, true); err != nil {
		msg := err.Error()
		var ref *switchRefusal
		if errors.As(err, &ref) {
			msg = ref.reason
		}
		n.o.Logger.Warn("cluster: the switch to " + req.Target + " is refused: " + msg)
		n.refuseSwitchRequest(req.ID, msg)
	}
}

// refuseSwitchRequest writes the result of the request id at step refused,
// unless id is not an id: then nothing names the CLI that waits.
func (n *Node) refuseSwitchRequest(id, msg string) {
	if !ids.ValidID(id) {
		return
	}
	res := SwitchResult{ID: id, Step: "refused", Message: msg}
	if err := withNodeLock(n.dir, func() error { return writeMarker(n.dir, SwitchResultFile, res) }); err != nil {
		n.o.Logger.Warn("cluster: the switch's result cannot be written", "error", err)
	}
}
