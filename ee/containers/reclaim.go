//go:build ee

package containers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The Engine makes a folder it has to mount something at as root, and a
// folder of root's in a project's files is one Sitebin can neither remove nor
// replace. It has no rights to change that, and asks the Engine: a helper
// container of Sitebin's own image runs `sitebin reclaim` as root, which
// gives those folders, and nothing else, to Sitebin's user.
//
// The helper runs no code of the project's and sees nothing but the files of
// that one site, or a folder that was set aside from them: no network, no other
// mount, a read-only root filesystem, and of root's rights only those to look
// into any folder and to change owners.

// reclaimTimeout bounds one helper container, its start and removal included.
const reclaimTimeout = 2 * time.Minute

// helperName is the site's helper container. No service can have the name:
// theirs start with "sb-".
func helperName(id string) string { return "sbr-" + id }

var _ ext.ContainerReclaimer = (*Manager)(nil)

// Reclaim: see ext.ContainerReclaimer. It runs under the site's lock like an
// apply, so Stop and Suspend end it.
func (m *Manager) Reclaim(ctx context.Context, id, files string) error {
	// The one thing that says what the helper may see.
	if !reclaimable(id, files) {
		return errors.New("containers: that is not the folder of a site's files")
	}
	m.mu.Lock()
	serr := m.setupErr
	m.mu.Unlock()
	if serr != nil {
		return serr
	}
	l := m.siteLock(id)
	if err := l.lockCtx(ctx); err != nil {
		// Not the Engine's silence, which the caller has to tell from it.
		return fmt.Errorf("containers: the project is busy: %v", err)
	}
	defer l.Unlock()
	ctx, done, ok := m.beginApply(ctx, id, reclaimTimeout)
	if !ok {
		return errors.New("containers: nothing is started on this node now")
	}
	defer done()
	helping := func(on bool) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if on {
			m.helped[id] = true
		} else {
			delete(m.helped, id)
		}
	}
	helping(true)
	defer helping(false)
	return m.reclaim(ctx, id, files)
}

// reclaimable reports whether files is the folder with the files of the site
// id, or one that a load of a dump set aside from them. Anything else would be
// the site's settings, another site's files, or all of them.
func reclaimable(id, files string) bool {
	name, ok := strings.CutPrefix(files, "sites/"+id+"/")
	service, aside := strings.CutPrefix(name, store.DatabaseSwapPrefix)
	return ids.ValidID(id) && ok && (name == "files" || aside && serviceName.MatchString(service))
}

// reclaim is Reclaim for a caller that has the site's lock and an apply's
// context.
func (m *Manager) reclaim(ctx context.Context, id, files string) (err error) {
	ctx, cancel := context.WithTimeout(ctx, reclaimTimeout)
	defer cancel()
	m.mu.Lock()
	self, mount := m.self, m.mount
	m.mu.Unlock()
	in, err := m.eng.ContainerInspect(ctx, self)
	if err != nil {
		return fmt.Errorf("containers: inspect Sitebin's own container: %w", err)
	}
	remove := func(ctx context.Context) error { return m.eng.ContainerRemove(ctx, helperName(id)) }
	if err := remove(ctx); err != nil { // one that a crash left
		return err
	}
	labels := m.objectLabels(id)
	labels[labelVolumes] = "checked" // or the project would look like one of an earlier version
	cid, err := m.eng.ContainerCreate(ctx, helperName(id), CreateBody{
		Image:      in.Image,
		User:       "0:0",
		Entrypoint: []string{"sitebin"},
		Cmd:        []string{"reclaim", m.cfg.DataDir, strconv.Itoa(m.uid), strconv.Itoa(m.gid)},
		WorkingDir: "/",
		Labels:     labels,
		HostConfig: HostConfig{
			Memory:         256 << 20,
			MemorySwap:     256 << 20,
			NanoCpus:       1e9,
			PidsLimit:      64,
			CapDrop:        []string{"ALL"},
			CapAdd:         []string{"CHOWN", "DAC_READ_SEARCH"},
			SecurityOpt:    []string{"no-new-privileges:true"},
			ReadonlyRootfs: true,
			// Over the image's own volume for the data folder, which would
			// be made anew otherwise.
			Mounts:        []Mount{mount.mountFor(files, m.cfg.DataDir, false)},
			RestartPolicy: RestartPolicy{Name: "no"},
			LogConfig:     LogConfig{Type: "json-file", Config: map[string]string{"max-size": "1m", "max-file": "1"}},
			NetworkMode:   "none",
		},
	})
	if err != nil {
		return fmt.Errorf("containers: create the helper: %w", err)
	}
	defer func() {
		// It goes however this ended, also when ctx did.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stopTimeout)
		defer cancel()
		err = errors.Join(err, remove(rctx))
	}()
	if err := m.eng.ContainerStart(ctx, cid); err != nil {
		return fmt.Errorf("containers: start the helper: %w", err)
	}
	code, err := m.eng.ContainerWait(ctx, cid)
	if err != nil {
		return fmt.Errorf("containers: wait for the helper: %w", err)
	}
	if code != 0 {
		out, _ := m.eng.ContainerLogs(ctx, cid, 5)
		return fmt.Errorf("containers: the helper ended with %d: %s", code, strings.TrimSpace(out))
	}
	return nil
}

// ReclaimCommand is `sitebin reclaim`, what the helper container runs.
func ReclaimCommand() ext.Command {
	return ext.Command{
		Usage: "usage: sitebin reclaim <folder> <uid> <gid>\n\n" +
			"Gives every folder below <folder> that belongs to root to uid:gid. Sitebin runs it\n" +
			"by itself, in a container of its own, on the files of a site.",
		Run: func(_ context.Context, env ext.CommandEnv, args []string) error {
			if len(args) != 3 || !path.IsAbs(args[0]) {
				return ext.ErrUsage
			}
			uid, uerr := strconv.Atoi(args[1])
			gid, gerr := strconv.Atoi(args[2])
			if uerr != nil || gerr != nil || uid <= 0 || gid < 0 {
				return ext.ErrUsage
			}
			root, err := os.OpenRoot(args[0])
			if err != nil {
				return err
			}
			defer root.Close()
			n, err := fsx.GiveFolders(root, uid, gid)
			fmt.Fprintln(env.Stdout, n, "folder(s) of root's given to", args[1]+":"+args[2])
			if err != nil {
				// This ends in the server's log, where no folder of a
				// customer's is named.
				return errors.New("not all of them: " + fsx.Kinds(err))
			}
			return nil
		},
	}
}
