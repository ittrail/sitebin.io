package sitebinstorage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/caddyserver/certmagic"
)

// --- the shared contract -------------------------------------------

// The vectors in testdata/contract.json hold Caddy's own FileStorage, this
// module and the writer's certstore (TestContractThroughTheWriter, in the
// main module) to the same answers. A case marked peer is a follower's: the
// writer answers it at its cluster prefix, which a follower's relay sends
// to. FileStorage has no such side and skips it.

type contractStep struct {
	Op        string          `json:"op"`
	Key       string          `json:"key"`
	Value     *string         `json:"value,omitempty"`
	Recursive bool            `json:"recursive,omitempty"`
	Want      json.RawMessage `json:"want,omitempty"`
	WantErr   string          `json:"want_err,omitempty"`
}

type contractCase struct {
	Name  string         `json:"name"`
	Peer  bool           `json:"peer,omitempty"`
	Steps []contractStep `json:"steps"`
}

func loadContract(t *testing.T) []contractCase {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "contract.json"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var cases []contractCase
	if err := dec.Decode(&cases); err != nil {
		t.Fatalf("contract.json: %v", err)
	}
	return cases
}

// storages are the two sides of the contract, each over a fresh folder: the
// reference, Caddy's FileStorage, and this module over a fake backend that
// speaks the storage protocol over the module's own folder (on the writer, the
// node's copy is the writer's), as a follower's relay hands it on for a peer
// case. Only the module has a peer side.
var storages = []struct {
	name string
	peer bool
	make func(t *testing.T, peer bool) certmagic.Storage
}{
	{"FileStorage", false, func(t *testing.T, _ bool) certmagic.Storage { return &certmagic.FileStorage{Path: t.TempDir()} }},
	{"module", true, func(t *testing.T, peer bool) certmagic.Storage {
		dir := t.TempDir()
		f := newFake(t, dir)
		f.peer.Store(peer)
		return newModule(t, dir, f.url(), moduleOpts{})
	}},
}

func TestContract(t *testing.T) {
	cases := loadContract(t)
	for _, st := range storages {
		t.Run(st.name, func(t *testing.T) {
			ops := map[string]bool{}
			for _, c := range cases {
				t.Run(c.Name, func(t *testing.T) {
					if c.Peer && !st.peer {
						t.Skip("a follower's case: only the writer's cluster prefix answers it")
					}
					s := st.make(t, c.Peer)
					ctx := testCtx(t, 30*time.Second)
					for i, step := range c.Steps {
						ops[step.Op+fmt.Sprint(step.Recursive)] = true
						runStep(t, ctx, s, fmt.Sprintf("step %d (%s %s)", i, step.Op, step.Key), step)
					}
				})
			}
			for _, op := range []string{"storefalse", "loadfalse", "statfalse", "existsfalse", "deletefalse", "listfalse", "listtrue"} {
				if !ops[op] {
					t.Errorf("contract.json has no %s step", op)
				}
			}
		})
	}
}

func runStep(t *testing.T, ctx context.Context, s certmagic.Storage, what string, step contractStep) {
	t.Helper()
	switch {
	case step.WantErr == "", step.WantErr == "not_exist" && step.Op != "store":
	case step.WantErr == "exists" && step.Op == "store":
	default:
		t.Fatalf("%s: unknown want_err %q", what, step.WantErr)
	}
	notExist := func(err error) {
		t.Helper()
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s = %v, want not_exist", what, err)
		}
	}
	switch step.Op {
	case "store":
		if step.Value == nil {
			t.Fatalf("%s: no value", what)
		}
		err := s.Store(ctx, step.Key, []byte(*step.Value))
		if step.WantErr != "" { // exists: the writer refused it, and the module says so
			if err == nil {
				t.Fatalf("%s succeeded, want the writer's refusal", what)
			}
			return
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case "load":
		b, err := s.Load(ctx, step.Key)
		if step.WantErr != "" {
			notExist(err)
			return
		}
		var want string
		if err := json.Unmarshal(step.Want, &want); err != nil {
			t.Fatalf("%s: want: %v", what, err)
		}
		if err != nil || string(b) != want {
			t.Fatalf("%s = %q, %v; want %q", what, b, err, want)
		}
	case "stat":
		info, err := s.Stat(ctx, step.Key)
		if step.WantErr != "" {
			notExist(err)
			return
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var want struct {
			Key      string `json:"key"`
			Size     *int64 `json:"size"`
			Terminal bool   `json:"terminal"`
		}
		if err := json.Unmarshal(step.Want, &want); err != nil {
			t.Fatalf("%s: want: %v", what, err)
		}
		if info.Key != want.Key || info.IsTerminal != want.Terminal || (want.Size != nil && info.Size != *want.Size) {
			t.Fatalf("%s = %+v, want %s", what, info, step.Want)
		}
		if info.Modified.IsZero() {
			t.Errorf("%s: no modification time", what)
		}
	case "exists":
		var want bool
		if err := json.Unmarshal(step.Want, &want); err != nil {
			t.Fatalf("%s: want: %v", what, err)
		}
		if got := s.Exists(ctx, step.Key); got != want {
			t.Fatalf("%s = %v, want %v", what, got, want)
		}
	case "delete":
		if err := s.Delete(ctx, step.Key); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	case "list":
		got, err := s.List(ctx, step.Key, step.Recursive)
		if step.WantErr != "" {
			notExist(err)
			return
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for i := range got {
			// FileStorage joins a recursive key's tail with the
			// platform's separator.
			got[i] = filepath.ToSlash(got[i])
		}
		var want []string
		if err := json.Unmarshal(step.Want, &want); err != nil {
			t.Fatalf("%s: want: %v", what, err)
		}
		sort.Strings(got)
		if !slices.Equal(got, want) {
			t.Fatalf("%s = %q, want %q", what, got, want)
		}
	default:
		t.Fatalf("%s: unknown op", what)
	}
}

// --- lock rows, against both ------------------------------------------------------------------

func TestContractLocks(t *testing.T) {
	for _, st := range storages {
		t.Run(st.name, func(t *testing.T) {
			t.Run("a second Lock returns only after Unlock", func(t *testing.T) {
				s := st.make(t, false)
				ctx := testCtx(t, 30*time.Second)
				const name = "issue_cert_example.test"
				if err := s.Lock(ctx, name); err != nil {
					t.Fatal(err)
				}
				got := make(chan error, 1)
				go func() { got <- s.Lock(ctx, name) }()
				select {
				case err := <-got:
					t.Fatalf("the second Lock returned while the first held it: %v", err)
				case <-time.After(300 * time.Millisecond):
				}
				if err := s.Unlock(ctx, name); err != nil {
					t.Fatal(err)
				}
				select {
				case err := <-got:
					if err != nil {
						t.Fatalf("the second Lock: %v", err)
					}
				case <-time.After(10 * time.Second):
					t.Fatal("the second Lock did not return after Unlock")
				}
				if err := s.Unlock(ctx, name); err != nil {
					t.Fatal(err)
				}
			})
			t.Run("Lock honours the context", func(t *testing.T) {
				s := st.make(t, false)
				ctx := testCtx(t, 30*time.Second)
				const name = "storage_clean"
				if err := s.Lock(ctx, name); err != nil {
					t.Fatal(err)
				}
				short, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
				defer cancel()
				err := bounded(t, 10*time.Second, "a cancelled Lock", func() error { return s.Lock(short, name) })
				if err == nil {
					t.Fatal("a Lock whose context ended succeeded")
				}
				if !errors.Is(err, context.DeadlineExceeded) {
					t.Errorf("a Lock whose context ended = %v, want the context's error", err)
				}
				if err := s.Unlock(ctx, name); err != nil {
					t.Fatal(err)
				}
			})
		})
	}

	// On the module only: a holder that stops refreshing loses the lock
	// once the fake's 200 ms lease runs out, and its Unlock says so.
	t.Run("module/a holder that stops refreshing loses the lock", func(t *testing.T) {
		leaseTiming(t)
		dir := t.TempDir()
		f := newFake(t, dir)
		f.setLease(200 * time.Millisecond)
		stale := newModule(t, dir, f.url(), moduleOpts{refreshEvery: time.Hour})
		other := newModule(t, dir, f.url(), moduleOpts{})
		ctx := testCtx(t, 30*time.Second)
		const name = "issue_cert_example.test"
		if err := stale.Lock(ctx, name); err != nil {
			t.Fatal(err)
		}
		// The next holder's lease is long: only the lapse is timed.
		f.setLease(10 * time.Second)
		if err := bounded(t, 10*time.Second, "Lock of a lapsed lock", func() error { return other.Lock(ctx, name) }); err != nil {
			t.Fatalf("Lock of a lapsed lock: %v", err)
		}
		err := stale.Unlock(ctx, name)
		if !errors.Is(err, errLockLost) {
			t.Errorf("the lapsed holder's Unlock = %v, want the lock lost", err)
		}
		// The lapsed holder's Unlock never frees the new holder's lock.
		short, cancel := context.WithTimeout(ctx, 300*time.Millisecond)
		defer cancel()
		if err := stale.Lock(short, name); err == nil {
			t.Error("the new holder's lock was freed by the lapsed holder's Unlock")
		}
		if err := other.Unlock(ctx, name); err != nil {
			t.Errorf("the new holder's Unlock: %v", err)
		}
	})
}

// --- the key rules -------------------------------------------------------------------------------

// Every row of testdata/keys.json, which units.ValidCaddyKey reads too.
func TestKeyVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var rows []struct {
		Key   string `json:"key"`
		Valid bool   `json:"valid"`
	}
	if err := dec.Decode(&rows); err != nil {
		t.Fatalf("keys.json: %v", err)
	}
	valid, invalid := 0, 0
	for _, r := range rows {
		if got := validKey(r.Key); got != r.Valid {
			t.Errorf("validKey(%.80q) = %v, want %v", r.Key, got, r.Valid)
		}
		if r.Valid {
			valid++
		} else {
			invalid++
		}
	}
	if valid < 10 || invalid < 10 {
		t.Fatalf("keys.json has %d valid and %d invalid rows", valid, invalid)
	}
}

// Every row of testdata/locknames.json, which certstore's validName test
// reads too: the name is a protocol lock name exactly
// when the row says so (the module's rule, and the fake's copy of the
// writer's), and the module sends the row's name for it, one the protocol
// accepts. The rows pin the mapping, StorageKeys.Safe included, so a
// certmagic bump that changes it fails here.
func TestLockNameVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "locknames.json"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var rows []struct {
		Name  string `json:"name"`
		Valid bool   `json:"valid"`
		Sent  string `json:"sent"`
	}
	if err := dec.Decode(&rows); err != nil {
		t.Fatalf("locknames.json: %v", err)
	}
	valid, invalid := 0, 0
	for _, r := range rows {
		if got := validLockName(r.Name); got != r.Valid {
			t.Errorf("validLockName(%.40q) = %v, want %v", r.Name, got, r.Valid)
		}
		if got := fakeLockName(r.Name); got != r.Valid {
			t.Errorf("the fake's rule for %.40q = %v, want %v", r.Name, got, r.Valid)
		}
		if got := lockName(r.Name); got != r.Sent {
			t.Errorf("lockName(%.40q) = %.40q, want %.40q", r.Name, got, r.Sent)
		}
		if !validLockName(r.Sent) {
			t.Errorf("the name sent for %.40q, %.40q, is no protocol lock name", r.Name, r.Sent)
		}
		if r.Valid {
			valid++
		} else {
			invalid++
		}
	}
	if valid < 5 || invalid < 5 {
		t.Fatalf("locknames.json has %d valid and %d invalid rows", valid, invalid)
	}
}
