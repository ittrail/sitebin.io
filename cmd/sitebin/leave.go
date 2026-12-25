package main

import (
	"errors"
	"fmt"
	"log/slog"
	"os"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// endSlack is what the rest of a planned end may take once Caddy ended: the
// last statistics, the cluster listener, the journal. A container's stop
// timeout covers the lead, the grace and this.
const endSlack = 25 * time.Second

// finisher is the Caddy a planned end lets finish (*supervisor.Caddy).
type finisher interface {
	Linger()
	Finish()
	Done() <-chan error
}

// leaveRotation is the first part of a planned end (a signal) of a cluster
// node. The node says it stops (ext.ClusterStopping), and while everything
// still runs, its health listener included, it serves on for the lead, so
// that the distributor sends new visitors to another node before a port
// closes here. Then Caddy takes no new connection and finishes what is open,
// to the last byte the clients have to read (Linger).
// leaveRotation returns once Caddy ended or the grace ran out, and serve()
// ends the run as it ends any other: what Caddy still holds is cut there.
//
// What must not wait ends the wait at once: a second signal; the node's own
// end, which is its role change or its removal; a listener that failed; a
// Caddy that is gone before it was asked. All but the signal are the run's
// error, as they are outside a planned end.
//
// A single instance waits for nothing: no other node takes its new visitors,
// so each second here would be one in which nobody is served. Nor does a
// node whose Stopping answers that there is nothing to wait for.
func leaveRotation(node ext.ClusterNode, caddy finisher, again <-chan os.Signal, errs, ended <-chan error, log *slog.Logger) error {
	sn, ok := node.(ext.ClusterStopping)
	if !ok {
		return nil
	}
	lead, grace := sn.Stopping()
	if lead <= 0 && grace <= 0 {
		return nil
	}
	log.Info("cluster: this node leaves the rotation, finishes what is open and ends; a second signal ends it at once. "+
		"A container is killed once its stop timeout ran out (Docker's stop_grace_period, 10s unless set)",
		"lead", lead, "grace", grace, "stop_timeout", lead+grace+endSlack)
	start := time.Now()
	caddy.Linger()

	// cut waits for what ends the wait early; the timer and Caddy's own end
	// are the caller's.
	cut := func(over <-chan time.Time, caddyEnds func(error) error) (goesOn bool, err error) {
		select {
		case <-over:
			return true, nil
		case err := <-caddy.Done():
			return false, caddyEnds(err)
		case <-again:
			log.Warn("cluster: a second signal ends this node now; what is still open is cut")
			return false, nil
		case err := <-errs:
			return false, err
		case err := <-ended:
			if err == nil {
				err = errors.New("the cluster node ended")
			}
			return false, err
		}
	}

	t := time.NewTimer(lead)
	defer t.Stop()
	if goesOn, err := cut(t.C, func(err error) error { return fmt.Errorf("caddy exited: %w", err) }); !goesOn {
		return err
	}
	caddy.Finish()
	t.Reset(grace)
	ranOut, err := cut(t.C, func(error) error {
		log.Info("cluster: Caddy finished what was open; this node ends", "after", time.Since(start).Round(100*time.Millisecond))
		return nil
	})
	if ranOut {
		log.Warn("cluster: the stop grace ran out; what is still open is cut", "grace", grace)
	}
	return err
}
