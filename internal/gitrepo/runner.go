// Package gitrepo wraps the system git binary. Every git process it starts
// runs with a fixed environment and a fixed -c list, so a repository (which a
// user controls) cannot change how git behaves on the server.
package gitrepo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

var (
	// ErrNoGit means the git binary was not found.
	ErrNoGit = errors.New("gitrepo: git binary not found")
	// ErrBusy means every git process slot stayed taken for the whole wait.
	ErrBusy = errors.New("gitrepo: too many git processes running")
	// ErrNotRepo means a directory holds no repository.
	ErrNotRepo = errors.New("gitrepo: not a git repository")
)

// acquireWait bounds how long acquire waits for a free slot.
const acquireWait = 5 * time.Second

// The memory bounds of every git process, beside the -c ones in commandWith.
const (
	// AllocLimit is GIT_ALLOC_LIMIT: git dies rather than make any single
	// allocation above it. A pack is attacker-controlled, and a delta a few
	// bytes long can claim a result of gigabytes, which index-pack would
	// otherwise allocate in one piece.
	AllocLimit = "256m"
	// BigFileThreshold is core.bigFileThreshold: a blob above it is stored
	// and streamed whole, never deltified or read into memory in one piece,
	// so a single file larger than AllocLimit still pushes and clones.
	BigFileThreshold = "64m"
)

// The bounds of one smart HTTP response (Options.ResponseIdle and
// ResponseMax): a client that stops reading never holds a process slot for
// longer than ResponseIdle, and none holds one for longer than ResponseMax.
const (
	DefaultResponseIdle = 2 * time.Minute
	DefaultResponseMax  = 30 * time.Minute
)

// Options configure a Runner.
type Options struct {
	Bin          string // git binary name or path; empty means "git"
	StateDir     string // <data>/gitstate: empty config, home, empty hooks
	MaxProcesses int    // git processes at once; below 1 means 4
	// ResponseIdle is how long one write of a smart HTTP response may wait
	// for the client; ResponseMax bounds the whole response. Zero means
	// DefaultResponseIdle and DefaultResponseMax; tests shorten them.
	ResponseIdle time.Duration
	ResponseMax  time.Duration
	// Owner is the uid and gid git runs as when this process is root: a
	// repository's content is its users', and none of root's business. nil
	// means this process's own. StateDir must be readable for it.
	Owner *[2]int
}

// Runner starts git processes.
type Runner struct {
	bin   string
	state string
	owner *[2]int

	// The process slots: how many there are and how many are taken, those of
	// each owner (WithSlotOwner), and who waits for one, the longest first.
	slotMu  sync.Mutex
	max     int
	running int
	held    map[string]int
	queue   []*slotWaiter

	responseIdle time.Duration
	responseMax  time.Duration
	// now is the clock Collect decides by and prunes from; a test moves it.
	now func() time.Time
}

// New finds the git binary and prepares the state directory.
func New(o Options) (*Runner, error) {
	if o.Bin == "" {
		o.Bin = "git"
	}
	bin, err := exec.LookPath(o.Bin)
	if err != nil {
		return nil, ErrNoGit
	}
	if o.MaxProcesses < 1 {
		o.MaxProcesses = 4
	}
	for _, d := range []string{o.StateDir, filepath.Join(o.StateDir, "home"), filepath.Join(o.StateDir, "empty-hooks"), filepath.Join(o.StateDir, "empty-template")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return nil, fmt.Errorf("gitrepo: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(o.StateDir, "empty.gitconfig"), nil, 0o644); err != nil {
		return nil, fmt.Errorf("gitrepo: %w", err)
	}
	if o.ResponseIdle <= 0 {
		o.ResponseIdle = DefaultResponseIdle
	}
	if o.ResponseMax <= 0 {
		o.ResponseMax = DefaultResponseMax
	}
	return &Runner{
		bin: bin, state: o.StateDir, max: o.MaxProcesses, held: make(map[string]int), owner: o.Owner,
		responseIdle: o.ResponseIdle, responseMax: o.ResponseMax, now: time.Now,
	}, nil
}

// command builds a git process for the repository dir, running in it. Its
// environment starts empty (only PATH is copied in) and the server's -c
// settings precede args.
func (r *Runner) command(ctx context.Context, dir string, args ...string) *exec.Cmd {
	return r.commandWith(ctx, dir, nil, nil, args...)
}

// commandWith is command plus extra -c settings ("key=value") and extra
// environment entries (such as GIT_PROTOCOL) for one call.
func (r *Runner) commandWith(ctx context.Context, dir string, extraC, extraEnv []string, args ...string) *exec.Cmd {
	full := []string{
		"-c", "core.hooksPath=" + filepath.Join(r.state, "empty-hooks"),
		"-c", "core.logAllRefUpdates=false",
		"-c", "receive.fsckObjects=true",
		"-c", "transfer.fsckObjects=true",
		// Benign oddities of old or foreign tools (GitHub accepts them):
		// a pushed history carrying one must not be refused for it.
		"-c", "receive.fsck.zeroPaddedFilemode=ignore",
		"-c", "receive.fsck.badTimezone=ignore",
		"-c", "receive.fsck.missingSpaceBeforeDate=ignore",
		"-c", "receive.autogc=false",
		"-c", "uploadpack.allowAnySHA1InWant=false",
		"-c", "pack.threads=1",
		"-c", "pack.windowMemory=64m",
		"-c", "core.packedGitLimit=128m",
		"-c", "core.bigFileThreshold=" + BigFileThreshold,
		// A push is always kept as the pack it came in (index-pack), never
		// exploded into one loose, separately compressed file per object
		// (unpack-objects), which can take many times the pack's bytes. The
		// receive.* name is set too: it would outrank transfer.*.
		"-c", "transfer.unpackLimit=1",
		"-c", "receive.unpackLimit=1",
	}
	for _, c := range extraC {
		full = append(full, "-c", c)
	}
	full = append(full, args...)
	cmd := exec.CommandContext(ctx, r.bin, full...)
	cmd.Dir = dir
	if r.owner != nil && os.Geteuid() == 0 {
		runAs(cmd, r.owner[0], r.owner[1])
	}
	// GIT_DIR names the repository outright, so git never searches the
	// directories above dir for one (a damaged repository would otherwise
	// send it up the data tree). cmd.Dir stays: init --bare . resolves its
	// "." against it.
	gitDir := dir
	if abs, err := filepath.Abs(dir); err == nil {
		gitDir = abs
	}
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"GIT_DIR=" + gitDir,
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=" + filepath.Join(r.state, "empty.gitconfig"),
		"HOME=" + filepath.Join(r.state, "home"),
		"GIT_TERMINAL_PROMPT=0",
		"GIT_ALLOC_LIMIT=" + AllocLimit,
	}
	cmd.Env = append(cmd.Env, extraEnv...)
	return cmd
}

// slotWaitKey carries a caller's own slot wait (WithSlotWait).
type slotWaitKey struct{}

// WithSlotWait lets the git calls made with ctx wait up to d for a process
// slot, instead of the five seconds a request gets. For bookkeeping that
// must not give up as easily: what a push changed is read after it, while
// other requests may hold every slot.
func WithSlotWait(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, slotWaitKey{}, d)
}

// slotOwnerKey carries whose request a git call belongs to (WithSlotOwner).
type slotOwnerKey struct{}

// WithSlotOwner counts the git calls made with ctx as owner's. One owner holds
// every slot but one as long as nobody else waits for one, and gets none beyond
// half of them while somebody does, so that no one's requests, however slowly
// they are answered, leave none for the others.
func WithSlotOwner(ctx context.Context, owner string) context.Context {
	return context.WithValue(ctx, slotOwnerKey{}, owner)
}

// slotWaiter is a call that waits for a slot.
type slotWaiter struct {
	owner string        // "" is nobody's: bound by nothing but the slots
	ready chan struct{} // closed once it has one
}

// admits reports whether w may have a slot now. The caller holds slotMu.
func (r *Runner) admits(w *slotWaiter) bool {
	if r.running >= r.max {
		return false
	}
	n := r.held[w.owner]
	if w.owner == "" || n < (r.max+1)/2 {
		return true
	}
	return n < r.max-1 && !slices.ContainsFunc(r.queue, func(o *slotWaiter) bool { return o.owner != w.owner })
}

// admit gives the free slots to those who may have one, the longest waiting
// first. The caller holds slotMu.
func (r *Runner) admit() {
	for {
		i := slices.IndexFunc(r.queue, r.admits)
		if i < 0 {
			return
		}
		w := r.queue[i]
		r.queue = slices.Delete(r.queue, i, i+1)
		r.running++
		if w.owner != "" {
			r.held[w.owner]++
		}
		close(w.ready)
	}
}

// release gives back the slot w has.
func (r *Runner) release(w *slotWaiter) {
	r.slotMu.Lock()
	defer r.slotMu.Unlock()
	r.running--
	if w.owner != "" {
		if r.held[w.owner]--; r.held[w.owner] == 0 {
			delete(r.held, w.owner)
		}
	}
	r.admit()
}

// acquire takes a process slot, waiting at most five seconds (or what
// WithSlotWait set, or until ctx ends) before it gives up with ErrBusy.
func (r *Runner) acquire(ctx context.Context) (release func(), err error) {
	wait := acquireWait
	if d, ok := ctx.Value(slotWaitKey{}).(time.Duration); ok && d > 0 {
		wait = d
	}
	w := &slotWaiter{ready: make(chan struct{})}
	w.owner, _ = ctx.Value(slotOwnerKey{}).(string)
	r.slotMu.Lock()
	r.queue = append(r.queue, w)
	r.admit()
	r.slotMu.Unlock()

	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-w.ready:
		return func() { r.release(w) }, nil
	case <-t.C:
	case <-ctx.Done():
	}
	r.slotMu.Lock()
	i := slices.Index(r.queue, w)
	if i >= 0 {
		r.queue = slices.Delete(r.queue, i, i+1)
		r.admit() // it may have held others back
	}
	r.slotMu.Unlock()
	if i < 0 {
		r.release(w) // it got one just now
	}
	return nil, ErrBusy
}

// Exists reports whether dir holds a git repository.
func Exists(dir string) bool {
	for _, n := range []string{"HEAD", "objects"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			return false
		}
	}
	return true
}

// Init creates a bare repository with main as its default branch. An existing
// repository is left as it is.
func (r *Runner) Init(dir string) error {
	if Exists(dir) {
		return nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	release, err := r.acquire(context.Background())
	if err != nil {
		return err
	}
	defer release()
	if out, err := r.command(context.Background(), dir, "init", "--bare", "--initial-branch=main", "--template="+filepath.Join(r.state, "empty-template"), ".").CombinedOutput(); err != nil {
		return fmt.Errorf("gitrepo: init: %w: %s", err, out)
	}
	return nil
}
