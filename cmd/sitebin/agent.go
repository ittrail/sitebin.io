package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/snapshots"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/termtext"
)

// runAgent is `sitebin agent`: run on the instance's HOST, beside its backups,
// it answers the instance over a unix socket the container mounts — the
// snapshots of a site, a snapshot now, and the instance restore.
func runAgent(args []string) error {
	s, err := parseAgent(args)
	if err != nil {
		return err
	}
	agent := snapshots.NewAgent(s.cfg)
	sock, gid := s.sock, s.gid

	if err := os.MkdirAll(filepath.Dir(sock), 0o750); err != nil {
		return err
	}
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		return err
	}
	// Only root and the container's group: customer containers never mount
	// the folder, and nothing else on the host needs it.
	if err := os.Chmod(sock, 0o660); err != nil {
		return err
	}
	if gid >= 0 {
		os.Chown(filepath.Dir(sock), -1, gid)
		if err := os.Chown(sock, -1, gid); err != nil {
			return err
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go agent.Run(ctx)
	srv := &http.Server{Handler: agent.Handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		// An instance restore half-way through a swap must finish first
		// (the unit's TimeoutStopSec allows for it); Recover handles one
		// cut short anyway.
		agent.WaitRestore(20 * time.Minute)
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		srv.Shutdown(sctx)
	}()
	slog.Info("sitebin agent up", "socket", sock, "gid", gid, "data", s.cfg.DataDir, "source", s.cfg.SourceID, "backup_now", len(s.cfg.BackupNow) > 0)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// agentSetup is what `sitebin agent` runs with: the agent's config, and the
// socket it serves on with the group that socket is given (-1: none).
type agentSetup struct {
	cfg  snapshots.AgentConfig
	sock string
	gid  int
}

// parseAgent reads the agent's flags and makes its config; it opens nothing.
func parseAgent(args []string) (agentSetup, error) {
	fs := flag.NewFlagSet("agent", flag.ContinueOnError)
	sock := fs.String("socket", "/run/sitebin-agent/agent.sock", "the unix socket to serve on; its folder is bind-mounted into the container")
	gid := fs.Int("socket-gid", -1, "the group the socket belongs to (default: the data directory's group, the container user's)")
	data := fs.String("data", "", "the HOST path of the instance's data directory (required)")
	state := fs.String("state", "/var/lib/sitebin-agent", "where the agent keeps its index and the restore's state")
	source := fs.String("source", "borg", "where the snapshots are: borg (the BORG_* environment) or dir")
	dir := fs.String("dir", "", "with -source dir: the folder of `sitebin backup` archives")
	backupNow := fs.String("backup-now", "", "the command that takes a snapshot now (a site restore asks for one first); empty: none")
	backupLock := fs.String("backup-lock", "", "the file the backup runs flock; held while the instance's data is swapped")
	statusDir := fs.String("status-dir", "", "the folder of the backup runs' last-<mode>.json notes")
	container := fs.String("container", "sitebin", "the instance's container")
	docker := fs.String("docker", "/var/run/docker.sock", "the Docker Engine's socket")
	if err := fs.Parse(args); err != nil {
		return agentSetup{}, err
	}
	if *data == "" {
		return agentSetup{}, errors.New("-data is required: the host path of the instance's data directory")
	}
	dataDir, err := filepath.Abs(*data)
	if err != nil {
		return agentSetup{}, err
	}
	if fi, err := os.Stat(dataDir); err != nil || !fi.IsDir() {
		return agentSetup{}, fmt.Errorf("-data %s is not a directory", dataDir)
	}
	var src snapshots.Source
	switch *source {
	case "borg":
		src = &snapshots.BorgSource{}
	case "dir":
		if *dir == "" {
			return agentSetup{}, errors.New("-source dir needs -dir")
		}
		src = &snapshots.DirSource{Dir: *dir}
	default:
		return agentSetup{}, fmt.Errorf("-source %q: borg or dir", *source)
	}
	owner := ownerOf(dataDir)
	if *gid < 0 && owner != nil {
		*gid = owner[1]
	}
	cfg := snapshots.AgentConfig{
		Source: src, SourceID: *source, StateDir: *state, DataDir: dataDir,
		BackupNow: strings.Fields(*backupNow), BackupLock: *backupLock, StatusDir: *statusDir,
		Container: *container, Docker: snapshots.NewDockerClient(*docker),
		Extract: func(dst string, r io.Reader) (warnings []string, err error) {
			warn := func(msg string) {
				fmt.Fprintln(os.Stderr, termtext.Lines(msg, ""))
				warnings = append(warnings, msg)
			}
			if _, err = restoreFrom(dst, r, restoreOpts{Owner: owner, Warn: warn}); err == nil {
				checkRestoredRepos(dst, owner, warn)
			}
			return warnings, err
		},
		Writer: agentWriter(dataDir, owner),
	}
	return agentSetup{cfg: cfg, sock: *sock, gid: *gid}, nil
}

// agentWriter is the agent's Writer for the data folder dataDir: the CLI
// write gate's answer, asked afresh for every snapshot now and instance
// restore, so that a cluster follower and a node waiting to resume as the
// writer refuse them. nil without the gate (no provider): never refuses.
//
// The agent is the host's long-running daemon, so it never keeps the node's
// CLI lock that the gate's yes holds: a switchover's exclusive hold would
// wait on it. That yes is finished at once, with nothing observed. And as
// the agent runs as root, the lock file the gate may just have created is
// given the data folder's owner (the container's user), whose commands and
// switchovers must open it.
func agentWriter(dataDir string, owner *[2]int) func() error {
	p, ok := ext.Get()
	if !ok {
		return nil
	}
	if _, ok := p.(ext.CLIWriteGate); !ok {
		return nil
	}
	return func() error {
		w, err := cliWrites(dataDir)
		if err != nil {
			return err
		}
		if w.Finish == nil {
			return nil // no gate here: a single instance
		}
		if owner != nil {
			lock := filepath.Join(dataDir, filepath.FromSlash(store.ClusterCLILockFile))
			if err := os.Lchown(lock, owner[0], owner[1]); err != nil && !errors.Is(err, os.ErrNotExist) {
				slog.Warn("sitebin agent: the node's CLI lock file could not be given the data folder's owner", "file", lock, "err", err)
			}
		}
		return w.Finish()
	}
}
