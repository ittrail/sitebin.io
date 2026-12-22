package store

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

// ComposeFile is the file at a container site's root that declares what runs.
const ComposeFile = "sitebin-container-compose.yaml"

// MaxComposeBytes bounds the compose file. A real one is a few hundred bytes;
// the bound keeps a hostile one from costing anything to read every tick.
const MaxComposeBytes = 64 << 10

// Observed container states, as the runtime reports them.
const (
	ContainerStarting = "starting"
	ContainerRunning  = "running"
	ContainerStopped  = "stopped"
	ContainerError    = "error"
)

// ContainerMeta is a container site's state. It has two halves with two
// writers, and keeping them apart is what lets the runtime be a reconciler
// rather than a command queue:
//
//   - desired state (Enabled, RestartSeq) is written by the core — the API
//     handlers — and never by the runtime;
//   - observed state (everything else) is written only by the runtime,
//     through ext.SiteService.SetContainerState.
//
// The runtime re-applies a project whenever the compose file's hash or
// RestartSeq differs from what it last applied, which is how every write path
// — WebDAV and FTP included — restarts a project without telling anyone.
//
// Limits — the operator's own resource limits per service — are desired
// state too, written by the core on the admin console's order. They are not
// part of what the runtime re-applies on: a running container is updated in
// place, never recreated, when they change.
type ContainerMeta struct {
	Enabled    bool                       `json:"enabled"`
	RestartSeq int                        `json:"restart_seq,omitempty"`
	Limits     map[string]ContainerLimits `json:"limits,omitempty"`

	Status      string     `json:"status,omitempty"`
	Message     string     `json:"message,omitempty"`
	AppliedHash string     `json:"applied_hash,omitempty"`
	AppliedSeq  int        `json:"applied_seq,omitempty"`
	AppliedAt   *time.Time `json:"applied_at,omitempty"`
	// RanHash is the compose file the project last ran with, by its whole
	// SHA-256. A later file that was refused or failed leaves it as it is,
	// unlike AppliedHash. See RanWith.
	RanHash    string             `json:"ran_hash,omitempty"`
	Services   []ContainerService `json:"services,omitempty"`
	ObservedAt *time.Time         `json:"observed_at,omitempty"`
}

// ContainerService is one service as it was last applied.
type ContainerService struct {
	Name    string   `json:"name"`
	Image   string   `json:"image"`
	Egress  bool     `json:"egress,omitempty"`
	Volumes []string `json:"volumes,omitempty"`
	// Ports are the ports the service speaks HTTP on (compose http:). Which
	// address serves which of them is the site's Addresses and DomainTargets.
	Ports []int `json:"ports,omitempty"`
	// State is Docker's word for the container: running, restarting, exited…
	State string `json:"state,omitempty"`
	// Host is what Caddy proxies to: the service's container and, after a
	// dot, the project network it is asked for on ("sb-<site>-<service>" and
	// "sb-<site>"). A state recorded before the network was part of it has
	// the container alone; see dialHost.
	Host string `json:"host,omitempty"`
	// Limits are what was last applied to its container; absent on one
	// created before they were recorded.
	Limits ContainerLimits `json:"limits,omitzero"`
}

// ContainerLimits are one container's memory, CPU and process limits. A zero
// field is not set: an operator's value inherits it from the instance
// default.
type ContainerLimits struct {
	MemoryMB int     `json:"memory_mb,omitempty"`
	CPUs     float64 `json:"cpus,omitempty"`
	Pids     int     `json:"pids,omitempty"`
}

// RanWith is the hash of the compose file the project last ran with, "" for
// one that never ran. A state recorded before RanHash was kept answers its
// applied hash, which is shorter, if anything ever ran: that is the file it
// ran with, or, rarely and harmlessly, a later one that version refused.
func (m *ContainerMeta) RanWith() string {
	switch {
	case m == nil:
		return ""
	case m.RanHash == "" && m.AppliedAt != nil:
		return m.AppliedHash
	}
	return m.RanHash
}

// Upstream answers where a request for endpoint ("service:port") goes:
// "<service host>:<port>". ok=false means the running project declares no
// such port, or the project is not running — and a container site is never
// served any other way.
func (m *ContainerMeta) Upstream(endpoint string) (string, bool) {
	if m == nil || !m.Enabled || m.Status != ContainerRunning {
		return "", false
	}
	name, port, ok := SplitEndpoint(endpoint)
	if !ok {
		return "", false
	}
	for _, s := range m.Services {
		if s.Name == name && s.Host != "" && slices.Contains(s.Ports, port) {
			return s.dialHost() + ":" + strconv.Itoa(port), true
		}
	}
	return "", false
}

// dialHost is Host, always with the project's network: Docker then answers
// the name from that network or not at all. A Host recorded without it gets
// the site's own, which is what the container's name starts with; the
// runtime records the full one when it next looks at the project.
func (s ContainerService) dialHost() string {
	if strings.Contains(s.Host, ".") {
		return s.Host
	}
	return s.Host + "." + strings.TrimSuffix(s.Host, "-"+s.Name)
}

// SplitEndpoint splits "service:port".
func SplitEndpoint(endpoint string) (service string, port int, ok bool) {
	name, p, found := strings.Cut(endpoint, ":")
	if !found || name == "" {
		return "", 0, false
	}
	n, err := strconv.Atoi(p)
	if err != nil || n < 1 || n > 65535 {
		return "", 0, false
	}
	return name, n, true
}

// ReadCompose returns the site's compose file. ErrNotFound when there is
// none; ErrTooLarge past MaxComposeBytes; ErrBadPath when it is not a regular
// file (a container can have replaced it with a link).
func (s *Store) ReadCompose(site *Site) ([]byte, error) {
	root, err := os.OpenRoot(site.FilesDir())
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer root.Close()
	f, _, err := fsx.OpenRegular(root, ComposeFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, ErrNotFound
		}
		if errors.Is(err, fsx.ErrNotRegular) {
			return nil, ErrBadPath
		}
		return nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxComposeBytes+1))
	if err == nil && len(b) > MaxComposeBytes {
		return nil, ErrTooLarge
	}
	return b, err
}

// ValidVolumeFolder reports whether name can be a volume: one path segment
// the store would accept as an upload, and not a hidden name (Sitebin's own
// markers are hidden, and so is nothing a customer means to mount).
func ValidVolumeFolder(name string) bool {
	if name == "" || strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") {
		return false
	}
	c, err := CleanRelPath(name)
	return err == nil && c == name
}

// PrepareVolume makes sure the root folder name exists as a real directory
// and returns its path relative to the data root, slash-separated
// ("sites/<id>/files/<name>"), which the runtime turns into a mount.
//
// It is checked to be a directory and NOT a link immediately before the
// runtime mounts it: Docker resolves a bind source on the host, so a folder a
// container had swapped for a link to / would mount the host's root.
func (s *Store) PrepareVolume(site *Site, name string) (string, error) {
	o, err := s.begin()
	if err != nil {
		return "", err
	}
	defer o.done()
	if !ValidVolumeFolder(name) {
		return "", fmt.Errorf("%w: %q is not a folder name", ErrBadPath, name)
	}
	root, err := s.openContent(site)
	if err != nil {
		return "", err
	}
	defer root.Close()
	if err := o.change(func() error {
		err := root.Mkdir(name, 0o755)
		if err == nil {
			// A new, empty folder of the site's tree: no lock of the
			// site's is held, so the change marks it.
			o.mark(SiteUnit(site.ViewID), true)
		}
		if err != nil && !os.IsExist(err) {
			return err
		}
		return nil
	}); err != nil {
		return "", err
	}
	fi, err := root.Lstat(name)
	if err != nil {
		return "", err
	}
	if !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("%w: %q is not a folder", ErrBadPath, name)
	}
	rel, err := filepath.Rel(s.root, filepath.Join(site.FilesDir(), name))
	if err != nil {
		return "", err
	}
	return filepath.ToSlash(rel), nil
}

// PurgeSpecials removes what only a container can have made and a file site
// must not hold: every symlink, named pipe, socket and device in the site's
// files. It returns how many it removed. Leaving container mode calls it
// after the containers are gone, before the files are served: Caddy's file
// server follows a link, and a request for a pipe never ends.
//
// A folder a container closed is opened while it looks inside, and has its
// permissions back afterwards (fsx.WalkUnlocked): the web server would serve
// what stays open. A folder it cannot go through all the same is
// ErrUnreadable.
func (s *Store) PurgeSpecials(site *Site) (int, error) {
	o, err := s.begin()
	if err != nil {
		return 0, err
	}
	defer o.done()
	n := 0
	err = o.change(func() error {
		defer o.mark(SiteUnit(site.ViewID), true)
		n, err = purgeSpecials(site, true, nil, func(err error) error { return err })
		return err
	})
	return n, err
}

// SiteMode is the mode of the site in the folder siteDir. It is for a
// restore, which has no store open.
func SiteMode(siteDir string) (string, error) {
	meta, err := readMeta(siteDir)
	return meta.Mode, err
}

// PurgeRestored removes what PurgeSpecials does from the site in the folder
// siteDir after a restore wrote it, and calls removed with the path below
// files/ of each entry that went. An archive from before the site became a
// container site gives it back its old settings, but leaves what its
// containers made since among its files, and nothing else would look for it
// there: no such site left container mode. A container site keeps its links,
// and a folder without settings is no site, so both are left alone.
//
// The error is the first about what could not be looked at or removed. All the
// rest went all the same.
//
// It is for a restore alone, which writes the data folder itself while no
// server runs on it: it is no op of a store.
func PurgeRestored(siteDir string, removed func(name string)) error {
	meta, err := readMeta(siteDir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil || meta.Mode == ModeContainer {
		return err
	}
	var first error
	_, err = purgeSpecials(&Site{Meta: meta, dir: siteDir}, true, removed, func(err error) error {
		if first == nil {
			first = err
		}
		return nil
	})
	return errors.Join(first, err)
}

// SweepSpecials removes what PurgeSpecials does from a file site that was a
// container site: one that left container mode while only its links were
// removed may still hold pipes. It answers how many entries it removed. A
// container site, a locked one and one that never had a container are left
// alone; it decides that under the site lock, so the site does not become a
// container site meanwhile, whose links are its app's.
//
// Permissions stay as they are: what nobody can read is not served either,
// and here no scan follows. A folder that cannot be read, or not changed, is
// passed by.
func (s *Store) SweepSpecials(site *Site) (int, error) {
	o, err := s.begin()
	if err != nil {
		return 0, err
	}
	defer o.done()
	l := o.lockSiteIfChanged(site.ViewID)
	l.Lock()
	defer l.Unlock()
	meta, err := readMeta(site.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, ErrNotFound
		}
		return 0, err
	}
	if !meta.LeftContainers() || meta.IsLocked() {
		return 0, nil
	}
	n := 0
	err = o.changeIf(func() (bool, error) {
		n, err = purgeSpecials(site, false, nil, func(err error) error {
			if errors.Is(err, fs.ErrPermission) || errors.Is(err, ErrUnreadable) || errors.Is(err, fsx.ErrNotDir) {
				return nil
			}
			return err
		})
		return n > 0, err
	})
	return n, err
}

// LeftContainers reports whether the site was a container site and is a file
// site now.
func (m Meta) LeftContainers() bool { return m.Container != nil && m.Mode != ModeContainer }

// purgeSpecials is the walk of all three. With unlock it opens the folders a
// container closed for as long as it is in them. It calls removed, unless that
// is nil, with each entry it removed. failed decides about what it cannot
// remove or go through: nil passes it by, an error ends the walk.
func purgeSpecials(site *Site, unlock bool, removed func(name string), failed func(err error) error) (n int, err error) {
	root, err := OpenServedRoot(site)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, nil
		}
		return 0, err
	}
	defer root.Close()
	walk := fsx.WalkAll
	if unlock {
		walk = func(root *os.Root, fn fsx.WalkFunc, skip func(string, error) error) error {
			return fsx.WalkUnlocked(root, false, fn, skip)
		}
	}
	err = walk(root, func(p string, fi fs.FileInfo, _ func() (string, error)) error {
		if fi.Mode()&fs.ModeSymlink == 0 && !fsx.Special(fi.Mode()) {
			return nil
		}
		if err := root.Remove(filepath.FromSlash(p)); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return failed(err)
		}
		n++
		if removed != nil {
			removed(p)
		}
		return nil
	}, func(p string, err error) error {
		if werr := walkedPast(p, err); werr != nil {
			err = werr
		} // else what is there now has not been looked at
		return failed(err)
	})
	return n, err
}
