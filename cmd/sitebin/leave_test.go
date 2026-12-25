package main

import (
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// leavingNode is a cluster node with the seam: it answers Stopping with lead
// and grace.
type leavingNode struct {
	gateNode
	lead, grace time.Duration
}

func (n *leavingNode) Stopping() (lead, grace time.Duration) {
	return n.lead, n.grace
}

// finishingCaddy is the Caddy the end asks to finish: it ends openFor after
// it was asked.
type finishingCaddy struct {
	openFor time.Duration
	once    sync.Once
	lingers time.Time // when it was told to keep closed connections; zero: never
	asked   time.Time // zero: never asked
	done    chan error
}

func newFinishingCaddy(openFor time.Duration) *finishingCaddy {
	return &finishingCaddy{openFor: openFor, done: make(chan error, 1)}
}

func (c *finishingCaddy) Linger() { c.lingers = time.Now() }

func (c *finishingCaddy) Finish() {
	c.once.Do(func() {
		c.asked = time.Now()
		time.AfterFunc(c.openFor, func() { c.exit(nil) })
	})
}

func (c *finishingCaddy) exit(err error) { c.done <- err; close(c.done) }

func (c *finishingCaddy) Done() <-chan error { return c.done }

// leaveCase is one planned end: what happens around it, and when it is over.
type leaveCase struct {
	name        string
	lead, grace time.Duration
	openFor     time.Duration  // how long what is open takes once Caddy finishes
	during      func(leaveRig) // what happens meanwhile, on its own goroutine
	asked       time.Duration  // when Caddy was asked to finish; <0: never
	over        time.Duration  // when the end goes on
	err         string         // part of the error it answers; "" for none
	log         []string       // what the log says
}

type leaveRig struct {
	caddy *finishingCaddy
	again chan os.Signal
	errs  chan error
	ended chan error
}

// A planned end of a cluster node: the node leaves the rotation and serves
// on for the lead, so that new visitors go elsewhere before a port closes;
// then Caddy finishes what is open, up to the grace. What must not wait ends
// it: a second signal, the node's own end (its role changed), a listener
// that failed, a Caddy that is gone.
func TestLeaveRotation(t *testing.T) {
	const lead, grace = 5 * time.Second, 2 * time.Minute
	after := func(d time.Duration, fn func(leaveRig)) func(leaveRig) {
		return func(r leaveRig) { time.Sleep(d); fn(r) }
	}
	role := errors.Join(errors.New("this node's role is another"), ext.ErrRoleChanged)
	for _, c := range []leaveCase{
		{name: "nothing open", lead: lead, grace: grace, asked: lead, over: lead,
			log: []string{"leaves the rotation", "lead=5s", "grace=2m0s", "stop_timeout=2m30s"}},
		{name: "a download that finishes", lead: lead, grace: grace, openFor: 40 * time.Second,
			asked: lead, over: lead + 40*time.Second},
		{name: "one that takes longer than the grace", lead: lead, grace: grace, openFor: time.Hour,
			asked: lead, over: lead + grace, log: []string{"level=WARN", "still open is cut"}},
		{name: "no distributor asks the node", grace: grace, openFor: time.Second, asked: 0, over: time.Second},
		{name: "a second signal in the lead", lead: lead, grace: grace,
			during: after(2*time.Second, func(r leaveRig) { r.again <- syscall.SIGTERM }),
			asked:  -1, over: 2 * time.Second, log: []string{"second signal"}},
		{name: "a second signal while Caddy finishes", lead: lead, grace: grace, openFor: time.Hour,
			during: after(20*time.Second, func(r leaveRig) { r.again <- syscall.SIGTERM }),
			asked:  lead, over: 20 * time.Second, log: []string{"second signal"}},
		{name: "the node's role changes", lead: lead, grace: grace, openFor: time.Hour,
			during: after(20*time.Second, func(r leaveRig) { r.ended <- role; close(r.ended) }),
			asked:  lead, over: 20 * time.Second, err: "role is another"},
		{name: "the node ends in the lead", lead: lead, grace: grace,
			during: after(time.Second, func(r leaveRig) { close(r.ended) }),
			asked:  -1, over: time.Second, err: "the cluster node ended"},
		{name: "a listener fails", lead: lead, grace: grace, openFor: time.Hour,
			during: after(20*time.Second, func(r leaveRig) { r.errs <- errors.New("internal listener: gone") }),
			asked:  lead, over: 20 * time.Second, err: "internal listener: gone"},
		{name: "Caddy exits in the lead", lead: lead, grace: grace,
			during: after(time.Second, func(r leaveRig) { r.caddy.exit(errors.New("exit status 1")) }),
			asked:  -1, over: time.Second, err: "caddy exited: exit status 1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := leaveRig{caddy: newFinishingCaddy(c.openFor), again: make(chan os.Signal, 1),
					errs: make(chan error, 1), ended: make(chan error, 1)}
				if c.during != nil {
					go c.during(r)
				}
				logs := &lockedBuffer{}
				start := time.Now()
				err := leaveRotation(&leavingNode{lead: c.lead, grace: c.grace}, r.caddy, r.again, r.errs, r.ended,
					slog.New(slog.NewTextHandler(logs, nil)))
				if d := time.Since(start); d != c.over {
					t.Errorf("the end went on after %v, want %v", d, c.over)
				}
				// Before Caddy closes a connection because of this end, it
				// knows that the connection has to outlast it.
				if !r.caddy.lingers.Equal(start) {
					t.Errorf("Caddy was told of the planned end at %v, want at its start, %v", r.caddy.lingers, start)
				}
				switch {
				case c.asked < 0 && !r.caddy.asked.IsZero():
					t.Errorf("Caddy was asked to finish after %v, want never", r.caddy.asked.Sub(start))
				case c.asked >= 0 && r.caddy.asked.IsZero():
					t.Error("Caddy was never asked to finish")
				case c.asked >= 0 && r.caddy.asked.Sub(start) != c.asked:
					t.Errorf("Caddy was asked to finish after %v, want %v", r.caddy.asked.Sub(start), c.asked)
				}
				if got := errText(err); c.err == "" && err != nil || !strings.Contains(got, c.err) {
					t.Errorf("err = %v, want %q", err, c.err)
				}
				for _, want := range c.log {
					if !strings.Contains(logs.String(), want) {
						t.Errorf("the log says no %q:\n%s", want, logs)
					}
				}
				time.Sleep(2 * time.Hour) // what is still open ends, and with it the bubble's timers
			})
		})
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// What ends as it always did: a single instance, whose new visitors would
// wait for the restart and nothing else, a node without the seam, and a node
// that says there is nothing to wait for (no other node serves). Caddy is
// asked nothing and nothing is logged.
func TestLeaveRotationWaitsForNothing(t *testing.T) {
	for name, node := range map[string]ext.ClusterNode{
		"a single instance":                     nil,
		"a node without the seam":               gateNode{},
		"a node with nothing worth waiting for": &leavingNode{},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				caddy, logs, start := newFinishingCaddy(0), &lockedBuffer{}, time.Now()
				if err := leaveRotation(node, caddy, nil, nil, nil, slog.New(slog.NewTextHandler(logs, nil))); err != nil {
					t.Error(err)
				}
				if d := time.Since(start); d != 0 || !caddy.lingers.IsZero() || !caddy.asked.IsZero() || logs.Len() != 0 {
					t.Errorf("waited %v, told Caddy at %v, asked it at %v, logged %q; want none of it", d, caddy.lingers, caddy.asked, logs)
				}
			})
		})
	}
}
