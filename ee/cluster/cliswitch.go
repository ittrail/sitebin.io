//go:build ee

package cluster

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// `sitebin cluster switch <node>` runs in another process than
// the server: it writes SwitchRequestFile under the node lock, and the
// server's switch watcher on the writer takes it and runs the switchover,
// writing every step to SwitchResultFile (and HandoverFile). The CLI prints
// each step it sees, and removes the result once it holds a final outcome:
// the writer waits a moment for that at done before it ends. An
// unknown outcome is not final: the writer resends its confirm, and the
// switchover can still end done.

// switchRequestHeld: a request younger than this waits for the watcher,
// and a second switch is refused meanwhile.
const switchRequestHeld = 5 * time.Minute

// cliSwitch is `sitebin cluster switch <node> [--serve] [--force]`.
func cliSwitch(ctx context.Context, dataDir string, waits cliWaits, out io.Writer, args []string) error {
	var serve, force bool
	rest, err := parseFlagsAnywhere("switch", args, func(fs *flag.FlagSet) {
		fs.BoolVar(&serve, "serve", false, "")
		fs.BoolVar(&force, "force", false, "")
	})
	if err != nil {
		return err
	}
	if len(rest) != 1 {
		return usageErr("switch takes one node")
	}
	switch role, err := RoleOf(dataDir); {
	case err != nil:
		return err
	case role == "none":
		return ErrLeft
	case role == "pending":
		return errCLIPending
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return mapNoCluster(err)
	}
	st, err := NewStateStore(dataDir).Current()
	if err != nil {
		return mapNoCluster(err)
	}
	if st.Writer != id.NodeID {
		return onWriter(st)
	}
	var mk handoverMarker
	if has, err := readMarker(dataDir, HandoverFile, &mk); err != nil {
		return fmt.Errorf("the switchover record %s cannot be read: %w", HandoverFile, err)
	} else if has {
		return fmt.Errorf("a switchover to %s runs on this node (step %s); wait until it ends", nodeName(st, mk.Target), mk.Step)
	}
	if fresh, err := peersFresh(dataDir, time.Now()); err != nil {
		return fmt.Errorf("%s cannot be read: %w", PeersFile, err)
	} else if !fresh {
		return errors.New("the sitebin server on this node is not running; start it, then switch")
	}
	target := rest[0]
	name := nodeName(st, target)
	for _, w := range RestoreWarnings(dataDir) {
		fmt.Fprintf(out, "warning: %s\n", w)
	}
	req := SwitchRequest{ID: ids.New(), Target: target, Serve: serve, Force: force, At: time.Now()}
	if err := withNodeLock(dataDir, func() error {
		var waiting SwitchRequest
		if has, err := readMarker(dataDir, SwitchRequestFile, &waiting); err == nil && has && time.Since(waiting.At) < switchRequestHeld {
			return fmt.Errorf("a switch request from %s waits already; try again once it is taken", waiting.At.UTC().Format(time.RFC3339))
		}
		// An older request, or one that does not parse, is replaced: the
		// watcher would drop it.
		return writeMarker(dataDir, SwitchRequestFile, req)
	}); err != nil {
		return err
	}
	fmt.Fprintf(out, "asked the sitebin server to switch to %s\n", name)
	return waitSwitch(ctx, dataDir, waits, out, req, name)
}

// nodeName is the name of the member nameOrID, or nameOrID itself.
func nodeName(st State, nameOrID string) string {
	if e, ok := st.Find(nameOrID); ok {
		return e.Name
	}
	return nameOrID
}

// switchFinal reports whether res is a final outcome: done, refused or
// aborted. Unknown is not: the writer keeps resending its confirm, and the
// target's answer still decides.
func switchFinal(res SwitchResult) bool {
	return res.OK || res.Step == "refused" || res.Step == swAborted.String()
}

// unknownStatus is what the switch CLI adds to an unknown outcome it waited
// out.
const unknownStatus = "sitebin cluster status shows how it ends"

// waitSwitch waits up to waits.switchMax for the final outcome of req,
// printing every step of SwitchResultFile and HandoverFile once, and
// collects the result. At the bound the result stays: the server's
// switchover goes on. An unknown result is a step: the server writes it
// without a message first (swLogged), then with the regular one
// (unknownMessage), printed once, and the wait goes on. An unknown result
// with any other message ends it (swResumed: the operator resumed this
// node, which ends the switchover): it is collected and answered.
func waitSwitch(ctx context.Context, dataDir string, waits cliWaits, out io.Writer, req SwitchRequest, name string) error {
	deadline := time.Now().Add(waits.switchMax)
	seen := map[string]bool{}
	last := ""
	regular := strings.TrimPrefix(unknownMessage(name), "cluster: ")
	unknown := "" // the regular unknown message, once printed
	taken := false
	step := func(s string) {
		taken = true
		if s == "" || seen[s] {
			return
		}
		seen[s] = true
		last = s
		fmt.Fprintf(out, "switchover to %s: %s\n", name, s)
	}
	for {
		var res SwitchResult
		if has, err := readMarker(dataDir, SwitchResultFile, &res); err == nil && has && res.ID == req.ID {
			if switchFinal(res) {
				if err := collectSwitchResult(dataDir, req.ID); err != nil {
					fmt.Fprintf(out, "warning: the switch's result cannot be removed: %s\n", oneLine(err.Error()))
				}
				if res.OK {
					pause := (time.Duration(res.PauseMS) * time.Millisecond).Round(time.Millisecond)
					fmt.Fprintf(out, "%s is the writer of epoch %d; writes paused for %s\n", name, res.Epoch, pause)
					return nil
				}
				if res.Message == "" {
					return fmt.Errorf("the switch ended at %s", res.Step)
				}
				return errors.New(oneLine(res.Message))
			}
			step(res.Step)
			if res.Step == swUnknown.String() {
				switch msg := strings.TrimPrefix(res.Message, "cluster: "); {
				case msg == "": // the step before its message
				case msg == regular:
					if unknown == "" {
						unknown = msg
						fmt.Fprintf(out, "  %s\n", oneLine(msg))
					}
				default:
					if err := collectSwitchResult(dataDir, req.ID); err != nil {
						fmt.Fprintf(out, "warning: the switch's result cannot be removed: %s\n", oneLine(err.Error()))
					}
					return errors.New(oneLine(msg))
				}
			}
		}
		var mk handoverMarker
		if has, err := readMarker(dataDir, HandoverFile, &mk); err == nil && has && mk.ID == req.ID {
			step(mk.Step)
		}
		if !taken {
			if has, err := fileExists(abs(dataDir, SwitchRequestFile)); err == nil && !has {
				taken = true
			}
		}
		if !time.Now().Before(deadline) {
			if last == swUnknown.String() {
				// The regular message, also when only the step was seen
				// (in HandoverFile, or a result without its message).
				return fmt.Errorf("%s; %s", regular, unknownStatus)
			}
			return switchTimedOut(dataDir, waits, req, taken, last)
		}
		select {
		case <-ctx.Done():
			if !taken {
				if withdrawn, _ := withdrawSwitch(dataDir, req.ID); withdrawn {
					return fmt.Errorf("stopped waiting (%w); the switch request is withdrawn", ctx.Err())
				}
			}
			return fmt.Errorf("stopped waiting (%w); the switch goes on: see sitebin cluster status", ctx.Err())
		case <-time.After(waits.poll):
		}
	}
}

// switchTimedOut is the end of a wait that saw no outcome: a request
// nobody took is withdrawn.
func switchTimedOut(dataDir string, waits cliWaits, req SwitchRequest, taken bool, last string) error {
	within := shortDuration(waits.switchMax)
	if !taken {
		withdrawn, err := withdrawSwitch(dataDir, req.ID)
		if err != nil {
			return fmt.Errorf("the sitebin server did not take the switch request within %s, and it cannot be withdrawn: %w", within, err)
		}
		if withdrawn {
			return fmt.Errorf("the sitebin server did not take the switch request within %s; it is withdrawn", within)
		}
	}
	if last == "" {
		return fmt.Errorf("the switch request was taken, and its outcome did not come within %s; see sitebin cluster status", within)
	}
	return fmt.Errorf("the switch reached %s, and its outcome did not come within %s; see sitebin cluster status", last, within)
}

// withdrawSwitch removes the request id under the node lock while it is
// still there, and reports whether it did.
func withdrawSwitch(dataDir, id string) (bool, error) {
	withdrawn := false
	err := withNodeLock(dataDir, func() error {
		var req SwitchRequest
		if has, err := readMarker(dataDir, SwitchRequestFile, &req); err != nil || !has || req.ID != id {
			return nil
		}
		took, err := takeMarker(dataDir, SwitchRequestFile)
		withdrawn = took
		return err
	})
	return withdrawn, err
}

// collectSwitchResult removes SwitchResultFile under the node lock while it
// holds the result of the switch id.
func collectSwitchResult(dataDir, id string) error {
	return withNodeLock(dataDir, func() error {
		var res SwitchResult
		if has, err := readMarker(dataDir, SwitchResultFile, &res); err != nil || !has || res.ID != id {
			return err
		}
		_, err := takeMarker(dataDir, SwitchResultFile)
		return err
	})
}
