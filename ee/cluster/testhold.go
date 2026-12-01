//go:build ee

package cluster

import (
	"context"
	"strings"
	"time"
)

// The test hold is for the e2e's kill
// points: with SITEBIN_CLUSTER_TEST_HOLD set, a switchover's named step
// waits while TestHoldFile names it, so that the e2e can kill a node there.
// W's steps are paused, frozen, prepared and confirmed; T's are catching-up
// and committed.

const (
	// testHoldMax bounds one hold.
	testHoldMax = 5 * time.Minute
	// testHoldPoll is how often a hold reads TestHoldFile again.
	testHoldPoll = 100 * time.Millisecond
)

// hold waits while the test hold is on (Options.testHold) and TestHoldFile
// names step, at most testHoldMax by the node's clock and by the process's,
// and logs "cluster: test hold at <step>" once. It only ever delays: a file
// that is missing, cannot be read or names another step holds nothing, and
// the end of the node's run ends the hold.
func (n *Node) hold(step string) {
	if !n.o.testHold {
		return
	}
	n.mu.Lock()
	ctx := n.runCtx
	n.mu.Unlock()
	if ctx == nil {
		ctx = context.Background()
	}
	start, began := n.o.Now(), time.Now()
	tick := time.NewTicker(testHoldPoll)
	defer tick.Stop()
	for logged := false; n.holdNames(step); logged = true {
		if !logged {
			n.o.Logger.Info("cluster: test hold at " + step)
		}
		if n.o.Now().Sub(start) >= testHoldMax || time.Since(began) >= testHoldMax {
			n.o.Logger.Warn("cluster: the test hold of " + step + " ran out after " + shortDuration(testHoldMax))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

// holdNames reports whether TestHoldFile names step.
func (n *Node) holdNames(step string) bool {
	b, err := readFile(abs(n.dir, TestHoldFile))
	return err == nil && strings.TrimSpace(string(b)) == step
}
