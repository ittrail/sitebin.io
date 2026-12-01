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

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// `sitebin cluster resume` is the operator's word that
// no other node was promoted: a writer that waits in its start check, or one
// whose switchover's outcome is unknown, goes on as the writer. It runs
// beside the server, on a node the CLI write gate would refuse (pending, or
// frozen with HandoverFile), and writes the state and marker files under
// the node lock only.

// resumeTimeout is what resume says when the server did not take the
// resume within its wait.
const resumeTimeout = "the sitebin server has not taken the resume yet; if it restarted meanwhile, run sitebin cluster resume again"

// resumeUndecided is what resume says when the server took the resume but
// reached no role within the same wait.
const resumeUndecided = "the sitebin server took the resume but has not decided yet; sitebin cluster status shows how it ends"

// cliResume is `sitebin cluster resume [--yes]`, checked in this order:
//  1. the writer, with HandoverFile at a step where the target decides
//     (handoverTargetDecides: confirming, confirmed, unknown, ready,
//     done): the epoch E + 2 from (E, N) (BumpEpoch), then, in one
//     hold of the node lock, StartContainersFile, HandoverFile
//     removed, ResumeFile. A frozen running writer takes the marker, ends
//     and starts again; a waiting one takes the marker;
//  2. a pending node whose server runs (peers.json fresh): ResumeFile;
//  3. a pending node without its server: refused;
//  4. anything else: nothing to resume.
//
// Then it waits until the server took the marker and reached its role
// (waitResumed).
func cliResume(ctx context.Context, dataDir string, waits cliWaits, env ext.CommandEnv, out io.Writer, args []string) error {
	var yes bool
	rest, err := parseFlags("resume", args, func(fs *flag.FlagSet) { fs.BoolVar(&yes, "yes", false, "") })
	if err != nil {
		return err
	}
	if len(rest) != 0 {
		return usageErr("resume takes no arguments")
	}
	if left, err := fileExists(abs(dataDir, LeftFile)); err != nil {
		return err
	} else if left {
		return ErrLeft
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return mapNoCluster(err)
	}
	st, err := NewStateStore(dataDir).Current()
	if err != nil {
		return mapNoCluster(err)
	}
	var mk handoverMarker
	hasMk, err := readMarker(dataDir, HandoverFile, &mk)
	if err != nil {
		return fmt.Errorf("the switchover record %s cannot be read: %w", HandoverFile, err)
	}
	pending, err := fileExists(abs(dataDir, PendingFile))
	if err != nil {
		return err
	}
	if hasMk && st.Writer == id.NodeID {
		if decides, ok := handoverTargetDecides(mk.Step); ok && decides {
			return resumeSwitchover(ctx, dataDir, waits, env, out, id, st, mk, pending, yes)
		}
	}
	if pending {
		if fresh, err := peersFresh(dataDir, time.Now()); err != nil {
			return fmt.Errorf("%s cannot be read: %w", PeersFile, err)
		} else if !fresh {
			return errors.New("the sitebin server on this node is not running; start it, and run resume once it waits")
		}
		var pm pendingMarker
		if ok, err := readMarker(dataDir, PendingFile, &pm); !ok || err != nil {
			pm = pendingMarker{}
		}
		since := ""
		if !pm.Since.IsZero() {
			since = " since " + pm.Since.UTC().Format(time.RFC3339)
		}
		fmt.Fprintf(out, "this node was the writer of epoch %d and waits%s: %s.\n", st.Epoch, since, waitReason(pm))
		fmt.Fprintf(out, "resume makes it the writer of epoch %d again. It is safe only when no other node was promoted: make sure none was (sitebin cluster status on the others).\n", st.Epoch)
		if err := confirmYes(yes, env.Stdin, out); err != nil {
			return err
		}
		before, err := reportBefore(dataDir, false)
		if err != nil {
			return err
		}
		if err := withNodeLock(dataDir, func() error { return writeMarker(dataDir, ResumeFile, nil) }); err != nil {
			return fmt.Errorf("the resume marker cannot be written: %w", err)
		}
		return waitResumed(ctx, dataDir, waits, out, before)
	}
	role := "a follower"
	if st.Writer == id.NodeID {
		role = "the writer"
	}
	return fmt.Errorf("nothing to resume: this node is %s of epoch %d", role, st.Epoch)
}

// waitReason is why the wait pm records goes on.
func waitReason(pm pendingMarker) string {
	if pm.Why == "" {
		return "its start check has not decided whether it may go on as the writer"
	}
	return oneLine(pm.Why)
}

// targetAnswered: at these steps the switchover's target answered the
// confirm, so it took over as the writer of E + 1 (handover.go, steps 8 to
// 10); before them, at confirming and unknown, it has not answered.
var targetAnswered = map[string]bool{swConfirmed.String(): true, swReady.String(): true, swDone.String(): true}

// resumeSwitchover is step 1 of cliResume. A state already at E + 2 from
// (E, N) (a resume whose markers failed) is not bumped again.
func resumeSwitchover(ctx context.Context, dataDir string, waits cliWaits, env ext.CommandEnv, out io.Writer,
	id Identity, st State, mk handoverMarker, pending, yes bool) error {
	target := nodeName(st, mk.Target)
	if targetAnswered[mk.Step] {
		fmt.Fprintf(out, "this node was the writer of epoch %d and was handing over to %s (step %s); %s answered that it took over as the writer of epoch %d, but this node did not record that.\n",
			mk.Epoch, target, mk.Step, target, mk.Epoch+1)
		fmt.Fprintf(out, "resume makes this node the writer of epoch %d over %s's takeover. It is safe only when no other node was promoted: make sure %s no longer runs as the writer (sitebin cluster status on it); what it wrote as the writer is set aside once it follows.\n",
			mk.Epoch+2, target, target)
	} else {
		fmt.Fprintf(out, "this node was the writer of epoch %d and was handing over to %s (step %s); %s has not answered whether it took over.\n",
			mk.Epoch, target, mk.Step, target)
		fmt.Fprintf(out, "resume makes this node the writer of epoch %d. It is safe only when no other node was promoted: make sure %s did not take over (sitebin cluster status on it).\n",
			mk.Epoch+2, target)
	}
	if err := confirmYes(yes, env.Stdin, out); err != nil {
		return err
	}
	// The report before anything changes: a frozen writer may end at the
	// bump already, and its last report must not count as its successor's.
	before, err := reportBefore(dataDir, !pending)
	if err != nil {
		return err
	}
	from := journal.Position{Epoch: mk.Epoch, Seq: mk.Seq}
	if !resumedFrom(st, from) {
		next, err := NewStateStore(dataDir).BumpEpoch(id.NodeID, KindResume, time.Now(), from)
		if err != nil {
			return mapNoCluster(err)
		}
		st = next
	}
	if err := withNodeLock(dataDir, func() error {
		if err := writeMarker(dataDir, StartContainersFile, nil); err != nil {
			return err
		}
		if _, err := takeMarker(dataDir, HandoverFile); err != nil {
			return err
		}
		return writeMarker(dataDir, ResumeFile, nil)
	}); err != nil {
		return fmt.Errorf("this node took epoch %d, but its markers cannot be written: %w; run sitebin cluster resume again", st.Epoch, err)
	}
	fmt.Fprintf(out, "this node took epoch %d.\n", st.Epoch)
	return waitResumed(ctx, dataDir, waits, out, before)
}

// resumedFrom reports whether st is a resume's epoch taken from from: its
// epoch two above from's, its last history entry a resume from from.
func resumedFrom(st State, from journal.Position) bool {
	if st.Epoch != from.Epoch+2 || len(st.History) == 0 {
		return false
	}
	last := st.History[len(st.History)-1]
	return last.Kind == KindResume && last.FromEpoch == from.Epoch && last.FromSeq == from.Seq
}

// confirmYes asks for a typed yes unless yes is set.
func confirmYes(yes bool, in io.Reader, out io.Writer) error {
	if yes {
		return nil
	}
	fmt.Fprint(out, "type yes to resume: ")
	if strings.TrimSpace(readLine(in)) != "yes" {
		return errors.New("not confirmed: type yes, or give --yes; nothing changed")
	}
	return nil
}

// resumeBefore is what a resume's wait compares with: the report
// (peers.json) as it was before the resume, and whether the server ends
// and starts again to take the role (a frozen writer) rather than leaving
// its wait.
type resumeBefore struct {
	run      string
	starting bool
	restarts bool
}

// reportBefore reads the report before a resume, which is refused when it
// cannot be read, before anything is written: with no run to compare with,
// the report already on disk (a frozen writer's own) would count as the
// started node's. A missing report holds no run that could.
func reportBefore(dataDir string, restarts bool) (resumeBefore, error) {
	p, err := LoadPeers(dataDir)
	if err != nil {
		return resumeBefore{}, fmt.Errorf("%s cannot be read: %w", PeersFile, err)
	}
	return resumeBefore{run: p.Run, starting: p.Starting, restarts: restarts}, nil
}

// waitResumed waits up to waits.resumeMax until the server took ResumeFile
// and then until it reached a role, and says which. It never says an
// outcome the server has not reached:
//   - writer: the state names this node, no wait is left (PendingFile), and
//     a report (peers.json) that no start check wrote (Peers.Starting) and
//     that is not the one before the resume (another Run, or the same run
//     out of its start check) shows the node started in its role. A node
//     writes such a report only from its poll loop, which runs once Boot
//     has returned, so never before its start check decided; the report a
//     frozen writer wrote before it ended carries its own Run;
//   - pending: a wait is left once the resume marker is gone (a waiting
//     node removes its marker before it takes a resume, so a marker left
//     means a wait that goes on: a resume marker removed as older than the
//     wait, or a restart that waits again);
//   - follower: the state names another writer (a round adopted it);
//   - else the bound: resumeUndecided once the resume was taken, else
//     resumeTimeout.
func waitResumed(ctx context.Context, dataDir string, waits cliWaits, out io.Writer, before resumeBefore) error {
	deadline := time.Now().Add(waits.resumeMax)
	taken := false
	for {
		resume, rerr := fileExists(abs(dataDir, ResumeFile))
		pending, perr := fileExists(abs(dataDir, PendingFile))
		if rerr == nil && perr == nil {
			if !resume && !taken {
				taken = true
				if before.restarts {
					fmt.Fprintln(out, "the sitebin server took the resume and starts again")
				}
			}
			if taken {
				if done, err := resumeOutcome(dataDir, out, before, pending); done {
					return err
				}
			}
		}
		if !time.Now().Before(deadline) {
			if taken {
				return errors.New(resumeUndecided)
			}
			return errors.New(resumeTimeout)
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("stopped waiting (%w); see sitebin cluster status", ctx.Err())
		case <-time.After(waits.poll):
		}
	}
}

// resumeOutcome is one look at a taken resume: done once the server
// reached a role (waitResumed), with the error to answer.
func resumeOutcome(dataDir string, out io.Writer, before resumeBefore, pending bool) (bool, error) {
	if pending {
		var pm pendingMarker
		if ok, err := readMarker(dataDir, PendingFile, &pm); !ok || err != nil {
			return false, nil // gone meanwhile: the next look decides
		}
		return true, fmt.Errorf("this node waits again: %s; run sitebin cluster resume again once you are sure no other node was promoted", waitReason(pm))
	}
	id, err := LoadIdentity(dataDir)
	if err != nil {
		return true, mapNoCluster(err)
	}
	st, err := NewStateStore(dataDir).Current()
	if err != nil {
		return false, nil // a write in flight: the next look decides
	}
	if st.Writer != id.NodeID {
		return true, fmt.Errorf("this node did not resume: it follows %s, the writer of epoch %d", nodeName(st, st.Writer), st.Epoch)
	}
	p, err := LoadPeers(dataDir)
	if err != nil || p.Run == "" || p.Starting || p.Run == before.run && p.Starting == before.starting {
		return false, nil // the server has not started in its role yet
	}
	if before.restarts {
		fmt.Fprintf(out, "this node is the writer of epoch %d\n", st.Epoch)
	} else {
		fmt.Fprintf(out, "resumed: this node is the writer of epoch %d\n", st.Epoch)
	}
	return true, nil
}
