//go:build ee

package repl

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	// maxInbox bounds one change note the drain reads.
	maxInbox = 1 << 20
	// defaultInboxEvery and defaultContainerEvery are the loops' intervals
	// when the caller passes none.
	defaultInboxEvery     = time.Second
	defaultContainerEvery = 15 * time.Minute
)

// WriteInbox writes the CLI's change note: <units.InboxDir>/<unix ns>-<8 hex>.json
// below dataDir, durably (a temp file in the folder, fsynced, renamed, the
// folder fsynced; folder 0700, file 0600). Run as root, it refuses a folder
// that is a link or not the node's (CheckNodeFolder), and gives the folder
// and the note the node's user (GiveNodeOwner), whose server drains them. It
// writes nothing for no units.
func WriteInbox(dataDir string, us []InboxUnit) error {
	if len(us) == 0 {
		return nil
	}
	b, err := json.Marshal(Inbox{Units: us})
	if err != nil {
		return err
	}
	dir := filepath.Join(dataDir, filepath.FromSlash(units.InboxDir))
	if err := CheckNodeFolder(dataDir, dir); err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil && runtime.GOOS != "windows" {
		return err
	}
	if err := GiveNodeOwner(dataDir, dir); err != nil {
		return err
	}
	var rnd [4]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	name := fmt.Sprintf("%d-%s.json", time.Now().UnixNano(), hex.EncodeToString(rnd[:]))
	// The temp name does not end in .json, so the drain never reads it.
	tmp, err := os.CreateTemp(dir, name+".tmp-*")
	if err != nil {
		return err
	}
	ok := false
	defer func() {
		if !ok {
			os.Remove(tmp.Name())
		}
	}()
	_, err = tmp.Write(b)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o600); err != nil {
		return err
	}
	if err := GiveNodeOwner(dataDir, tmp.Name()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, name)); err != nil {
		return err
	}
	ok = true
	return syncDir(dir)
}

// syncDir fsyncs a folder so a new entry survives a crash; best effort where
// the platform or filesystem cannot (Windows, EINVAL, ENOTSUP).
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		if runtime.GOOS == "windows" {
			return nil
		}
		return err
	}
	err = d.Sync()
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	if runtime.GOOS == "windows" || errors.Is(err, syscall.EINVAL) || errors.Is(err, errors.ErrUnsupported) {
		return nil
	}
	return err
}

// RunInbox drains the CLI's change notes every interval (1 s when none is
// given) until ctx ends: each <units.InboxDir>/*.json is read, every unit
// name units.Parse accepts is marked in the journal, and the note is removed.
// A note that does not parse is removed with a warning, as is a name that is
// no unit; reconciliation covers whatever a lost note named. A round runs
// only while gate answers true (nil: always): a switchover holds the writer
// from its first step, and the notes then wait for DrainInbox.
func (w *Writer) RunInbox(ctx context.Context, every time.Duration, gate func() bool) {
	if every <= 0 {
		every = defaultInboxEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if gate == nil || gate() {
				w.drainInbox()
			}
		}
	}
}

// DrainInbox drains the CLI's change notes once, now, whatever RunInbox's
// gate says: a switchover's last drain, once no command writes any more
// (it holds the CLI lock) and before the journal is sealed.
func (w *Writer) DrainInbox() { w.drainInbox() }

func (w *Writer) drainInbox() {
	dir := filepath.Join(w.o.DataDir, filepath.FromSlash(units.InboxDir))
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		w.log.Warn("repl: the inbox cannot be listed", "err", err)
		return
	}
	for _, e := range ents { // in name order: oldest first
		name := e.Name()
		if !e.Type().IsRegular() || !strings.HasSuffix(name, ".json") {
			continue
		}
		p := filepath.Join(dir, name)
		b, err := readNote(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			w.log.Warn("repl: an inbox note cannot be read; it is kept and read again", "file", name, "err", err)
			continue
		}
		var in Inbox
		if b == nil || json.Unmarshal(b, &in) != nil {
			w.log.Warn("repl: an inbox note does not parse; it is removed, and reconciliation covers what it named", "file", name)
		} else {
			for _, iu := range in.Units {
				if _, err := units.Parse(iu.Unit); err != nil {
					w.log.Warn("repl: an inbox note names something that is no unit; it is left out", "file", name)
					continue
				}
				w.o.Journal.Mark(iu.Unit, iu.Fast)
			}
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			w.log.Warn("repl: an inbox note cannot be removed", "file", name, "err", err)
		}
	}
}

// readNote reads a note; nil, nil for one larger than maxInbox.
func readNote(p string) ([]byte, error) {
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxInbox+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxInbox {
		return nil, nil
	}
	return b, nil
}

// RunContainerTimer marks every running container site's unit every interval
// (15 min when none is given) until ctx ends: the apps' own writes are
// invisible to the store. An error of containerSites is logged and marks
// nothing that round. A round runs only while gate answers true (nil:
// always), as RunInbox's.
func (w *Writer) RunContainerTimer(ctx context.Context, every time.Duration, containerSites func() ([]string, error), gate func() bool) {
	if every <= 0 {
		every = defaultContainerEvery
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if gate != nil && !gate() {
				continue
			}
			list, err := containerSites()
			if err != nil {
				w.log.Error("repl: the running container sites cannot be listed; their data is not marked this round", "err", err)
				continue
			}
			for _, id := range list {
				if !ids.ValidID(id) {
					w.log.Warn("repl: a container site id is no view id; it is left out")
					continue
				}
				w.o.Journal.Mark(store.SiteUnit(id), true)
			}
		}
	}
}
