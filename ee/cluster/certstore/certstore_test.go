//go:build ee

package certstore

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// Caddy's storage through the writer.

// clock is a test's clock, moved by hand.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func newClock() *clock { return &clock{t: time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)} }

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) add(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// marks records the units the writer marked, as the node's journal hook
// names them (units.CaddyName).
type marks struct {
	mu    sync.Mutex
	units []string
}

func (m *marks) mark(key string) {
	m.mu.Lock()
	m.units = append(m.units, units.CaddyName(key))
	m.mu.Unlock()
}

// take returns the units marked since the last take, sorted.
func (m *marks) take() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	u := m.units
	m.units = nil
	sort.Strings(u)
	return u
}

// rig is a writer over <tmp>/caddy, served under prefix (LocalPrefix when
// empty) on a test server, with a bounded client.
type rig struct {
	dir    string
	w      *Writer
	srv    *httptest.Server
	prefix string
	cli    *http.Client
	marks  *marks
	clock  *clock
}

// peer is r's writer as a follower's relay reaches it: the same writer,
// folder, marks and clock, served under ClusterPrefix.
func (r *rig) peer(t *testing.T) *rig {
	t.Helper()
	p := *r
	p.prefix = ClusterPrefix
	p.srv = httptest.NewServer(r.w.Handler(ClusterPrefix))
	t.Cleanup(p.srv.Close)
	return &p
}

func newRig(t *testing.T) *rig {
	t.Helper()
	r := &rig{dir: filepath.Join(t.TempDir(), "caddy"), marks: &marks{}, clock: newClock()}
	w, err := NewWriter(WriterOptions{Dir: r.dir, Mark: r.marks.mark, Now: r.clock.Now,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil))}) // the failures are expected
	if err != nil {
		t.Fatal(err)
	}
	r.w = w
	r.srv = httptest.NewServer(w.Handler(LocalPrefix))
	t.Cleanup(r.srv.Close)
	r.cli = &http.Client{Timeout: 10 * time.Second}
	return r
}

// answer is a response, read whole.
type answer struct {
	status int
	header http.Header
	body   []byte
}

// code is the cluster error code of the answer, "" when it carries none.
func (a answer) code() string {
	var e struct {
		Error string `json:"error"`
	}
	json.Unmarshal(a.body, &e)
	return e.Error
}

// do asks the rig's writer: method, the operation's name, the query and a
// body (nil: none).
func (r *rig) do(t *testing.T, method, op string, q url.Values, body []byte) answer {
	t.Helper()
	return doAt(t, r.cli, r.srv.URL+cmp.Or(r.prefix, LocalPrefix)+"/"+op+"?"+q.Encode(), method, body)
}

func doAt(t *testing.T, cli *http.Client, u, method string, body []byte) answer {
	t.Helper()
	a, err := tryDo(cli, u, method, body)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// tryDo is doAt for a goroutine that is not the test's.
func tryDo(cli *http.Client, u, method string, body []byte) (answer, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, u, rd)
	if err != nil {
		return answer{}, err
	}
	resp, err := cli.Do(req)
	if err != nil {
		return answer{}, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return answer{}, err
	}
	return answer{status: resp.StatusCode, header: resp.Header, body: b}, nil
}

func key(k string) url.Values { return url.Values{"key": {k}} }

func (r *rig) store(t *testing.T, k, value string) answer {
	t.Helper()
	return r.do(t, "PUT", "store", key(k), []byte(value))
}

func (r *rig) mustStore(t *testing.T, k, value string) {
	t.Helper()
	if a := r.store(t, k, value); a.status != http.StatusNoContent {
		t.Fatalf("store %s = %d %s", k, a.status, a.body)
	}
}

func (r *rig) path(k string) string { return filepath.Join(r.dir, filepath.FromSlash(k)) }

// --- the shared contract ---------------------------------------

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
	Peer  bool           `json:"peer,omitempty"` // asked at ClusterPrefix, as a follower's relay sends it
	Steps []contractStep `json:"steps"`
}

func loadContract(t *testing.T) []contractCase {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "caddy", "sitebinstorage", "testdata", "contract.json"))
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

// list is FileStorage.List over the writer's folder, as the module answers
// it from its local copy: every entry below prefix (folders included), one
// level or all, as slash keys; a missing prefix is fs.ErrNotExist.
func list(dir, prefix string, recursive bool) ([]string, error) {
	var keys []string
	start := filepath.Join(dir, filepath.FromSlash(prefix))
	err := filepath.Walk(start, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if p == start {
			return nil
		}
		rel, err := filepath.Rel(start, p)
		if err != nil {
			return err
		}
		keys = append(keys, path.Join(prefix, filepath.ToSlash(rel)))
		if !recursive && info.IsDir() {
			return filepath.SkipDir
		}
		return nil
	})
	return keys, err
}

// Every vector of the shared contract, through the writer's handler over
// HTTP: store, load, stat and delete are the protocol's; exists is a stat
// that answered; list is the module's own, over the writer's folder. A peer
// case is asked at ClusterPrefix, every other at LocalPrefix, where the
// writer keeps FileStorage's parity.
func TestContractThroughTheWriter(t *testing.T) {
	cases := loadContract(t)
	ops := map[string]bool{}
	names := map[string]bool{}
	peers := 0
	for _, c := range cases {
		if names[c.Name] {
			t.Errorf("contract.json names %q twice", c.Name)
		}
		names[c.Name] = true
		if c.Peer {
			peers++
		}
		t.Run(c.Name, func(t *testing.T) {
			r := newRig(t)
			if c.Peer {
				r = r.peer(t)
			}
			for i, s := range c.Steps {
				what := fmt.Sprintf("step %d (%s %s)", i, s.Op, s.Key)
				ops[s.Op+fmt.Sprint(s.Recursive)] = true
				runStep(t, r, what, s)
			}
		})
	}
	for _, op := range []string{"storefalse", "loadfalse", "statfalse", "existsfalse", "deletefalse", "listfalse", "listtrue"} {
		if !ops[op] {
			t.Errorf("contract.json has no %s step", op)
		}
	}
	if peers == 0 {
		t.Error("contract.json has no peer case")
	}
}

func runStep(t *testing.T, r *rig, what string, s contractStep) {
	t.Helper()
	switch {
	case s.WantErr == "", s.WantErr == "not_exist" && s.Op != "store":
	case s.WantErr == "exists" && s.Op == "store":
	default:
		t.Fatalf("%s: unknown want_err %q", what, s.WantErr)
	}
	switch s.Op {
	case "store":
		if s.Value == nil {
			t.Fatalf("%s: no value", what)
		}
		a := r.store(t, s.Key, *s.Value)
		if s.WantErr != "" {
			if a.status != http.StatusConflict || a.code() != "EXISTS" {
				t.Fatalf("%s = %d %s, want 409 EXISTS", what, a.status, a.body)
			}
			return
		}
		if a.status != http.StatusNoContent {
			t.Fatalf("%s = %d %s", what, a.status, a.body)
		}
	case "load":
		a := r.do(t, "GET", "load", key(s.Key), nil)
		if s.WantErr != "" {
			if a.status != http.StatusNotFound {
				t.Fatalf("%s = %d %q, want 404", what, a.status, a.body)
			}
			return
		}
		var want string
		if err := json.Unmarshal(s.Want, &want); err != nil {
			t.Fatalf("%s: want: %v", what, err)
		}
		if a.status != http.StatusOK || string(a.body) != want {
			t.Fatalf("%s = %d %q, want 200 %q", what, a.status, a.body, want)
		}
	case "stat":
		a := r.do(t, "GET", "stat", key(s.Key), nil)
		if s.WantErr != "" {
			if a.status != http.StatusNotFound {
				t.Fatalf("%s = %d %s, want 404", what, a.status, a.body)
			}
			return
		}
		if a.status != http.StatusOK {
			t.Fatalf("%s = %d %s", what, a.status, a.body)
		}
		var want, got map[string]any
		if err := json.Unmarshal(s.Want, &want); err != nil {
			t.Fatalf("%s: want: %v", what, err)
		}
		if err := json.Unmarshal(a.body, &got); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		for k, v := range want {
			if fmt.Sprint(got[k]) != fmt.Sprint(v) {
				t.Errorf("%s: %s = %v, want %v (%s)", what, k, got[k], v, a.body)
			}
		}
	case "exists":
		a := r.do(t, "GET", "stat", key(s.Key), nil)
		var want bool
		if err := json.Unmarshal(s.Want, &want); err != nil {
			t.Fatalf("%s: want: %v", what, err)
		}
		if got := a.status == http.StatusOK; got != want || (!got && a.status != http.StatusNotFound) {
			t.Fatalf("%s = %d %s, want exists %v", what, a.status, a.body, want)
		}
	case "delete":
		if a := r.do(t, "POST", "delete", key(s.Key), nil); a.status != http.StatusNoContent {
			t.Fatalf("%s = %d %s", what, a.status, a.body)
		}
	case "list":
		got, err := list(r.dir, s.Key, s.Recursive)
		if s.WantErr != "" {
			if !errors.Is(err, fs.ErrNotExist) {
				t.Fatalf("%s = %v, %v; want not_exist", what, got, err)
			}
			return
		}
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		var want []string
		if err := json.Unmarshal(s.Want, &want); err != nil {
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

// --- the disk ---------------------------------------------------------------------------

// temps lists every temp file below dir.
func temps(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), units.CaddyTempPrefix) {
			out = append(out, p)
		}
		return nil
	})
	return out
}

// A store leaves the key's file with those bytes and Caddy's modes (0600 in
// 0700 folders) and no temp; a stat reports its size and mtime, a folder as
// not terminal and sizeless; a load returns the bytes; a delete of the file
// keeps its folder, as FileStorage does.
func TestStoreLoadStatDelete(t *testing.T) {
	r := newRig(t)
	const k = "certificates/local/example.test/example.test.crt"
	r.mustStore(t, k, "pem-1")
	b, err := os.ReadFile(r.path(k))
	if err != nil || string(b) != "pem-1" {
		t.Fatalf("the key's file = %q, %v", b, err)
	}
	if tmp := temps(t, r.dir); len(tmp) > 0 {
		t.Errorf("temp files left: %v", tmp)
	}
	if runtime.GOOS != "windows" {
		if fi, _ := os.Stat(r.path(k)); fi.Mode().Perm() != 0o600 {
			t.Errorf("the key's mode = %v, want 0600", fi.Mode().Perm())
		}
		for _, d := range []string{"certificates", "certificates/local", "certificates/local/example.test"} {
			if fi, _ := os.Stat(r.path(d)); fi.Mode().Perm() != 0o700 {
				t.Errorf("%s's mode = %v, want 0700", d, fi.Mode().Perm())
			}
		}
	}

	a := r.do(t, "GET", "load", key(k), nil)
	if a.status != http.StatusOK || string(a.body) != "pem-1" || a.header.Get("Cache-Control") != "no-store" {
		t.Errorf("load = %d %q Cache-Control %q", a.status, a.body, a.header.Get("Cache-Control"))
	}

	a = r.do(t, "GET", "stat", key(k), nil)
	var info struct {
		Key      string `json:"key"`
		Modified string `json:"modified"`
		Size     *int64 `json:"size"`
		Terminal bool   `json:"terminal"`
	}
	if err := json.Unmarshal(a.body, &info); a.status != http.StatusOK || err != nil {
		t.Fatalf("stat = %d %s (%v)", a.status, a.body, err)
	}
	fi, err := os.Stat(r.path(k))
	if err != nil {
		t.Fatal(err)
	}
	mod, err := time.Parse(time.RFC3339Nano, info.Modified)
	if err != nil || !mod.Equal(fi.ModTime()) {
		t.Errorf("stat modified %q (%v), want the file's mtime %v", info.Modified, err, fi.ModTime())
	}
	if info.Key != k || info.Size == nil || *info.Size != 5 || !info.Terminal {
		t.Errorf("stat = %s", a.body)
	}

	a = r.do(t, "GET", "stat", key("certificates/local"), nil)
	var raw map[string]any
	if err := json.Unmarshal(a.body, &raw); a.status != http.StatusOK || err != nil {
		t.Fatalf("stat of a folder = %d %s", a.status, a.body)
	}
	if raw["terminal"] != false || raw["key"] != "certificates/local" {
		t.Errorf("stat of a folder = %s, want terminal false", a.body)
	}
	if _, ok := raw["size"]; ok {
		t.Errorf("stat of a folder carries a size: %s", a.body)
	}
	if _, err := time.Parse(time.RFC3339Nano, fmt.Sprint(raw["modified"])); err != nil {
		t.Errorf("stat of a folder: modified %v", raw["modified"])
	}

	for _, op := range []string{"load", "stat"} {
		if a := r.do(t, "GET", op, key("certificates/none.crt"), nil); a.status != http.StatusNotFound || a.code() != "NOT_FOUND" {
			t.Errorf("%s of a missing key = %d %s, want 404 NOT_FOUND", op, a.status, a.body)
		}
	}
	// A folder holds no value.
	if a := r.do(t, "GET", "load", key("certificates/local"), nil); a.status != http.StatusNotFound {
		t.Errorf("load of a folder = %d %s, want 404", a.status, a.body)
	}

	if a := r.do(t, "POST", "delete", key(k), nil); a.status != http.StatusNoContent {
		t.Fatalf("delete = %d %s", a.status, a.body)
	}
	if _, err := os.Lstat(r.path(k)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the deleted key's file: %v", err)
	}
	if fi, err := os.Lstat(r.path("certificates/local/example.test")); err != nil || !fi.IsDir() {
		t.Errorf("the emptied folder is gone (%v); FileStorage keeps it", err)
	}
	if a := r.do(t, "POST", "delete", key("certificates/none.crt"), nil); a.status != http.StatusNoContent {
		t.Errorf("delete of a missing key = %d %s", a.status, a.body)
	}
}

// A value of 4 MiB stores; one byte more is 413 TOO_LARGE and nothing is
// written, whether the length is announced or not.
func TestStoreBound(t *testing.T) {
	r := newRig(t)
	if a := r.store(t, "big", strings.Repeat("x", maxValue)); a.status != http.StatusNoContent {
		t.Fatalf("store of 4 MiB = %d %s", a.status, a.body)
	}
	before := storetest.Take(t, r.dir, storetest.Options{})
	if a := r.store(t, "big2", strings.Repeat("x", maxValue+1)); a.status != http.StatusRequestEntityTooLarge || a.code() != "TOO_LARGE" {
		t.Errorf("store of 4 MiB + 1 = %d %s", a.status, a.body)
	}
	// Unannounced: a chunked body.
	req, _ := http.NewRequest("PUT", r.srv.URL+LocalPrefix+"/store?"+key("big3").Encode(), io.MultiReader(strings.NewReader(strings.Repeat("y", maxValue)), strings.NewReader("y")))
	req.ContentLength = -1
	resp, err := r.cli.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a chunked store over 4 MiB = %d", resp.StatusCode)
	}
	if d := storetest.Diff(before, storetest.Take(t, r.dir, storetest.Options{})); len(d) > 0 {
		t.Errorf("a refused store changed the folder:\n%s", strings.Join(d, "\n"))
	}
	if m := r.marks.take(); !slices.Equal(m, []string{"caddy/big"}) {
		t.Errorf("marks = %q", m)
	}
}

// A key whose last segment is 255 bytes stores: its temp is a 29-byte
// sibling, never the key plus a suffix.
func TestStoreLongName(t *testing.T) {
	r := newRig(t)
	k := "s/" + strings.Repeat("a", 255)
	if !units.ValidCaddyKey(k) {
		t.Fatal("the long key is not valid")
	}
	if a := r.store(t, k, "long"); a.status != http.StatusNoContent {
		t.Fatalf("store of a 255-byte name = %d %s", a.status, a.body)
	}
	if a := r.do(t, "GET", "load", key(k), nil); a.status != http.StatusOK || string(a.body) != "long" {
		t.Errorf("load = %d %q", a.status, a.body)
	}
	if tmp := temps(t, r.dir); len(tmp) > 0 {
		t.Errorf("temp files left: %v", tmp)
	}
	if n := len(tempName(".")); n != 29 {
		t.Errorf("a temp name is %d bytes, want 29", n)
	}
	if tn := tempName("a/b"); !strings.HasPrefix(tn, "a/b/"+units.CaddyTempPrefix) || !units.IsTemp(units.CaddyName(tn)) {
		t.Errorf("tempName(a/b) = %q: not the temp units knows", tn)
	}
}

// A store marks its key's unit; a prefix delete marks the unit of each file
// it removed (never a folder's, never a temp's) and leaves nothing of the
// prefix; a delete that removed nothing and a store that failed mark
// nothing.
func TestStoreMarksUnits(t *testing.T) {
	r := newRig(t)
	r.mustStore(t, "a/b.crt", "1")
	if m := r.marks.take(); !slices.Equal(m, []string{"caddy/a/b.crt"}) {
		t.Fatalf("store a/b.crt marked %q", m)
	}
	for _, k := range []string{"x/y/1.crt", "x/y/2.crt", "x/z.crt", "x/w/v/u.json"} {
		r.mustStore(t, k, k)
	}
	r.marks.take()
	// A temp a crash left, and an empty folder, inside the prefix.
	if err := os.WriteFile(r.path("x/y/"+units.CaddyTempPrefix+"0123456789abcdef"), []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(r.path("x/empty"), 0o700); err != nil {
		t.Fatal(err)
	}
	if a := r.do(t, "POST", "delete", key("x"), nil); a.status != http.StatusNoContent {
		t.Fatalf("delete x = %d %s", a.status, a.body)
	}
	want := []string{"caddy/x/w/v/u.json", "caddy/x/y/1.crt", "caddy/x/y/2.crt", "caddy/x/z.crt"}
	if m := r.marks.take(); !slices.Equal(m, want) {
		t.Errorf("delete x marked %q, want %q", m, want)
	}
	if _, err := os.Lstat(r.path("x")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the prefix's folder is still there: %v", err)
	}
	if _, err := os.Lstat(r.path("a/b.crt")); err != nil {
		t.Errorf("another key went: %v", err)
	}

	if a := r.do(t, "POST", "delete", key("x"), nil); a.status != http.StatusNoContent {
		t.Errorf("delete of a missing prefix = %d", a.status)
	}
	if a := r.do(t, "POST", "delete", key("q/r"), nil); a.status != http.StatusNoContent {
		t.Errorf("delete below a missing folder = %d", a.status)
	}
	// A store below a file, and onto a folder, fail.
	if a := r.store(t, "a/b.crt/c", "x"); a.status != http.StatusInternalServerError || a.code() != "INTERNAL" {
		t.Errorf("store below a file = %d %s", a.status, a.body)
	}
	if a := r.store(t, "a", "x"); a.status != http.StatusInternalServerError {
		t.Errorf("store onto a folder = %d %s", a.status, a.body)
	}
	if m := r.marks.take(); len(m) > 0 {
		t.Errorf("deletes of nothing and failed stores marked %q", m)
	}
	if tmp := temps(t, r.dir); len(tmp) > 0 {
		t.Errorf("a failed store left its temp: %v", tmp)
	}
}

// A disk failure is logged by its operation and cause, never by the key:
// not at the top and not inside os.Root's nested errors.
func TestDiskErrorsNameNoKey(t *testing.T) {
	var logs bytes.Buffer
	var mu sync.Mutex
	r := &rig{dir: filepath.Join(t.TempDir(), "caddy"), marks: &marks{}, clock: newClock()}
	w, err := NewWriter(WriterOptions{Dir: r.dir, Mark: r.marks.mark, Now: r.clock.Now,
		Logger: slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	r.w, r.cli = w, &http.Client{Timeout: 10 * time.Second}
	r.srv = httptest.NewServer(w.Handler(LocalPrefix))
	t.Cleanup(r.srv.Close)

	r.mustStore(t, "secretname.test/secretname.test.crt", "x")
	for _, c := range []struct{ method, op, key string }{
		{"PUT", "store", "secretname.test/secretname.test.crt/below"}, // below a file
		{"PUT", "store", "secretname.test"},                           // onto a folder: the rename fails
	} {
		if a := r.do(t, c.method, c.op, key(c.key), []byte("v")); a.status != http.StatusInternalServerError {
			t.Fatalf("%s %s = %d", c.op, c.key, a.status)
		} else if strings.Contains(string(a.body), "secretname") {
			t.Errorf("the answer names the key: %s", a.body)
		}
	}
	mu.Lock()
	s := logs.String()
	mu.Unlock()
	if !strings.Contains(s, "op=store") {
		t.Fatalf("the control: no failure was logged:\n%s", s)
	}
	if strings.Contains(s, "secretname") || strings.Contains(s, units.CaddyTempPrefix) {
		t.Errorf("the log names a key or a temp:\n%s", s)
	}

	// os.Root's errors nest a path inside a path.
	nested := &fs.PathError{Op: "mkdirat", Path: "secretname/a", Err: &fs.PathError{Op: "statat", Path: "secretname", Err: errors.New("path escapes from parent")}}
	if got := cause(fmt.Errorf("wrapped: %w", nested)); got != "mkdirat: statat: path escapes from parent" {
		t.Errorf("cause(nested) = %q", got)
	}
	if got := cause(&os.LinkError{Op: "rename", Old: "secretname/.t", New: "secretname/k", Err: fs.ErrExist}); strings.Contains(got, "secretname") {
		t.Errorf("cause(rename) = %q", got)
	}
	if got := cause(fmt.Errorf("secretname: %w", errNotAFolder)); strings.Contains(got, "secretname") {
		t.Errorf("cause(wrapped sentinel) = %q", got)
	}
}

// lockedWriter serialises a log's writes.
type lockedWriter struct {
	mu *sync.Mutex
	w  io.Writer
}

func (l lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// keyRow is a row of the shared key vectors.
type keyRow struct {
	Key   string `json:"key"`
	Valid bool   `json:"valid"`
}

// Every invalid key of the shared vectors, through every key operation, is
// 400 BAD_KEY, and the folder does not change; so is a missing, doubled or
// badly escaped key. A lock name outside 1-255 printable bytes without "/"
// is BAD_KEY too.
func TestRefusesBadKeys(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "caddy", "sitebinstorage", "testdata", "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	var rows []keyRow
	if err := json.Unmarshal(b, &rows); err != nil {
		t.Fatal(err)
	}
	r := newRig(t)
	r.mustStore(t, "certificates/local/a.test/a.test.crt", "crt")
	r.mustStore(t, "last_clean.json", "{}")
	r.marks.take()
	before := storetest.Take(t, r.dir, storetest.Options{})
	ops := []struct{ method, op string }{{"GET", "load"}, {"GET", "stat"}, {"PUT", "store"}, {"POST", "delete"}}
	refused := func(what, method, op, rawQuery string) {
		t.Helper()
		var body []byte
		if method == "PUT" {
			body = []byte("value")
		}
		a := doAt(t, r.cli, r.srv.URL+LocalPrefix+"/"+op+"?"+rawQuery, method, body)
		if a.status != http.StatusBadRequest || a.code() != "BAD_KEY" {
			t.Errorf("%s %s = %d %s, want 400 BAD_KEY", op, what, a.status, a.body)
		}
	}
	n := 0
	for _, row := range rows {
		if row.Valid {
			continue
		}
		n++
		for _, o := range ops {
			refused(fmt.Sprintf("%q", row.Key), o.method, o.op, key(row.Key).Encode())
		}
	}
	if n < 20 {
		t.Fatalf("only %d invalid rows in keys.json", n)
	}
	for _, o := range ops {
		refused("without a key", o.method, o.op, "")
		refused("with two keys", o.method, o.op, "key=a&key=b")
		refused("with a bad escape", o.method, o.op, "key=a%zz")
	}
	badNames := []string{"", "a/b", strings.Repeat("n", 256), "a b", "a\x00b", "café", "a\x7fb"}
	for _, name := range badNames {
		refused(fmt.Sprintf("name %q", name), "POST", "lock", url.Values{"name": {name}}.Encode())
		refused(fmt.Sprintf("name %q", name), "POST", "refresh", url.Values{"name": {name}, "token": {"t"}}.Encode())
		refused(fmt.Sprintf("name %q", name), "POST", "unlock", url.Values{"name": {name}, "token": {"t"}}.Encode())
	}
	if d := storetest.Diff(before, storetest.Take(t, r.dir, storetest.Options{})); len(d) > 0 {
		t.Errorf("refused requests changed the folder:\n%s", strings.Join(d, "\n"))
	}
	if m := r.marks.take(); len(m) > 0 {
		t.Errorf("refused requests marked %q", m)
	}
	// A valid name of 255 printable bytes is a lock.
	if a := r.do(t, "POST", "lock", url.Values{"name": {strings.Repeat("~", 255)}}, nil); a.status != http.StatusOK {
		t.Errorf("lock of a 255-byte name = %d %s", a.status, a.body)
	}
}

// Only the protocol's operations, each with its own method, are answered.
func TestUnknownOperations(t *testing.T) {
	r := newRig(t)
	for _, c := range []struct {
		method, op string
		status     int
	}{
		{"GET", "list", 404}, {"GET", "", 404}, {"GET", "load/x", 404},
		{"POST", "load", 405}, {"GET", "store", 405}, {"PUT", "delete", 405}, {"GET", "lock", 405},
	} {
		a := r.do(t, c.method, c.op, key("x"), nil)
		if a.status != c.status {
			t.Errorf("%s %s = %d %s, want %d", c.method, c.op, a.status, a.body, c.status)
		}
		if a.header.Get("Content-Type") != "application/json" {
			t.Errorf("%s %s: not the cluster's error shape: %q", c.method, c.op, a.header.Get("Content-Type"))
		}
	}
	// The other prefix is not served by this handler.
	a := doAt(t, r.cli, r.srv.URL+ClusterPrefix+"/load?key=x", "GET", nil)
	if a.status != http.StatusNotFound {
		t.Errorf("the cluster prefix on the local handler = %d", a.status)
	}
}

// Nothing goes through a link: a store below a link fails and puts nothing
// where it points, inside caddy/ or outside; a load below one finds
// nothing; a store onto a link replaces the link, never its target; a
// delete of a link removes the link alone.
func TestNeverFollowsALink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlinks: unix only")
	}
	r := newRig(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "x"), []byte("outside"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, r.path("certificates")); err != nil {
		t.Fatal(err)
	}
	r.mustStore(t, "inside/k", "in")
	if err := os.Symlink("inside", r.path("alias")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "x"), r.path("filelink")); err != nil {
		t.Fatal(err)
	}
	r.marks.take()
	outBefore := storetest.Take(t, outside, storetest.Options{})

	for _, k := range []string{"certificates/x", "certificates/y", "certificates/d/e", "alias/k", "alias/new"} {
		if a := r.store(t, k, "new"); a.status/100 == 2 {
			t.Errorf("store %s through a link = %d", k, a.status)
		}
	}
	for _, k := range []string{"certificates/x", "alias/k", "filelink"} {
		if a := r.do(t, "GET", "load", key(k), nil); a.status != http.StatusNotFound {
			t.Errorf("load %s through a link = %d %q", k, a.status, a.body)
		}
	}
	if a := r.do(t, "POST", "delete", key("certificates/x"), nil); a.status/100 == 2 {
		t.Errorf("delete below a link = %d", a.status)
	}
	if b, _ := os.ReadFile(r.path("inside/k")); string(b) != "in" {
		t.Errorf("a store through an inside link changed its target: %q", b)
	}
	if _, err := os.Lstat(r.path("inside/new")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a store through an inside link wrote its target: %v", err)
	}

	// A store onto a link replaces the link.
	r.mustStore(t, "filelink", "mine")
	if fi, err := os.Lstat(r.path("filelink")); err != nil || !fi.Mode().IsRegular() {
		t.Errorf("filelink after a store: %v %v", fi, err)
	}

	if a := r.do(t, "POST", "delete", key("certificates"), nil); a.status != http.StatusNoContent {
		t.Errorf("delete of the link = %d %s", a.status, a.body)
	}
	if _, err := os.Lstat(r.path("certificates")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the link is still there: %v", err)
	}
	if d := storetest.Diff(outBefore, storetest.Take(t, outside, storetest.Options{})); len(d) > 0 {
		t.Errorf("the link's target changed:\n%s", strings.Join(d, "\n"))
	}
	if m := r.marks.take(); !slices.Equal(m, []string{"caddy/filelink"}) {
		t.Errorf("marks = %q, want only the store onto filelink", m)
	}
}

// --- locks --------------------------------------------------------------------------

func (r *rig) lockOp(t *testing.T, op, name, token string) answer {
	t.Helper()
	q := url.Values{"name": {name}}
	if token != "" {
		q.Set("token", token)
	}
	return r.do(t, "POST", op, q, nil)
}

// Every row of the shared lock-name vectors (caddy/sitebinstorage/testdata/
// locknames.json, which the module reads too): the name is a lock name
// exactly when the row says so, and the name the module sends for it is one
// the writer locks and unlocks.
func TestLockNameVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "caddy", "sitebinstorage", "testdata", "locknames.json"))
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
	r := newRig(t)
	for _, row := range rows {
		if got := validName(row.Name); got != row.Valid {
			t.Errorf("validName(%.40q) = %v, want %v", row.Name, got, row.Valid)
		}
		if row.Valid {
			valid++
		} else {
			invalid++
			if a := r.lockOp(t, "lock", row.Name, ""); a.status != http.StatusBadRequest || a.code() != "BAD_KEY" {
				t.Errorf("lock %.40q = %d %s, want 400 BAD_KEY", row.Name, a.status, a.body)
			}
		}
		if !validName(row.Sent) {
			t.Errorf("the module sends %.40q for %.40q, which the writer refuses", row.Sent, row.Name)
			continue
		}
		tok := tokenOf(t, r.lockOp(t, "lock", row.Sent, ""))
		if a := r.lockOp(t, "unlock", row.Sent, tok); a.status != http.StatusNoContent {
			t.Errorf("unlock %.40q = %d %s", row.Sent, a.status, a.body)
		}
	}
	if valid < 5 || invalid < 5 {
		t.Fatalf("locknames.json has %d valid and %d invalid rows", valid, invalid)
	}
}

func tokenOf(t *testing.T, a answer) string {
	t.Helper()
	var v struct {
		Token string `json:"token"`
	}
	if a.status != http.StatusOK || json.Unmarshal(a.body, &v) != nil || v.Token == "" {
		t.Fatalf("lock = %d %s", a.status, a.body)
	}
	if len(v.Token) != 32 || strings.Trim(v.Token, "0123456789abcdef") != "" {
		t.Errorf("token %q: not 16 bytes of hex", v.Token)
	}
	return v.Token
}

// A lock is a lease of LockLease from its grant or last refresh: held, it
// refuses a second lock with 409 LOCKED and Retry-After 1; refreshed at 9
// s it holds on; 10 s after the last refresh it is free and the second lock
// wins; the first holder's refresh and unlock are then LOCK_LOST.
func TestLockLease(t *testing.T) {
	r := newRig(t)
	const name = "issue_cert_example.test"
	t1 := tokenOf(t, r.lockOp(t, "lock", name, ""))
	locked := func(when string) {
		t.Helper()
		a := r.lockOp(t, "lock", name, "")
		if a.status != http.StatusConflict || a.code() != "LOCKED" || a.header.Get("Retry-After") != "1" {
			t.Fatalf("lock %s = %d %s Retry-After %q, want 409 LOCKED", when, a.status, a.body, a.header.Get("Retry-After"))
		}
	}
	locked("while held")
	// Another name is another lock.
	other := tokenOf(t, r.lockOp(t, "lock", "storage_clean", ""))
	if other == t1 {
		t.Error("two locks got the same token")
	}

	r.clock.add(9 * time.Second)
	if a := r.lockOp(t, "refresh", name, t1); a.status != http.StatusNoContent {
		t.Fatalf("refresh at 9 s = %d %s", a.status, a.body)
	}
	r.clock.add(9 * time.Second)
	locked("9 s after the refresh")
	r.clock.add(time.Second)
	t2 := tokenOf(t, r.lockOp(t, "lock", name, ""))
	if t2 == t1 {
		t.Fatal("the second lock got the first token")
	}
	for _, op := range []string{"unlock", "refresh"} {
		if a := r.lockOp(t, op, name, t1); a.status != http.StatusConflict || a.code() != "LOCK_LOST" {
			t.Errorf("%s with the old token = %d %s, want 409 LOCK_LOST", op, a.status, a.body)
		}
	}
	locked("after the old holder's unlock")
	if a := r.lockOp(t, "unlock", name, t2); a.status != http.StatusNoContent {
		t.Fatalf("unlock = %d %s", a.status, a.body)
	}
	if a := r.lockOp(t, "unlock", name, t2); a.status != http.StatusConflict || a.code() != "LOCK_LOST" {
		t.Errorf("a second unlock = %d %s", a.status, a.body)
	}
	t3 := tokenOf(t, r.lockOp(t, "lock", name, ""))

	// A lease that ran out is lost to its holder even when nobody took it.
	r.clock.add(LockLease)
	if a := r.lockOp(t, "refresh", name, t3); a.status != http.StatusConflict || a.code() != "LOCK_LOST" {
		t.Errorf("refresh of a run-out lease = %d %s", a.status, a.body)
	}
	if a := r.lockOp(t, "unlock", "never_locked", "x"); a.status != http.StatusConflict || a.code() != "LOCK_LOST" {
		t.Errorf("unlock of a free name = %d %s", a.status, a.body)
	}
	// refresh and unlock need the token.
	for _, op := range []string{"refresh", "unlock"} {
		if a := r.lockOp(t, op, name, ""); a.status != http.StatusConflict && a.status != http.StatusBadRequest {
			t.Errorf("%s without a token = %d", op, a.status)
		}
	}
	// Locks never touch the folder.
	if ents, _ := os.ReadDir(r.dir); len(ents) > 0 {
		t.Errorf("locks wrote to the folder: %v", ents)
	}
}

// The lease table forgets what ran out: it does not grow with names nobody
// holds.
func TestLocksForgetRunOutLeases(t *testing.T) {
	r := newRig(t)
	for i := range 100 {
		tokenOf(t, r.lockOp(t, "lock", fmt.Sprintf("n%d", i), ""))
	}
	r.clock.add(LockLease)
	tokenOf(t, r.lockOp(t, "lock", "last", ""))
	r.w.locks.mu.Lock()
	n := len(r.w.locks.held)
	r.w.locks.mu.Unlock()
	if n != 1 {
		t.Errorf("the table holds %d leases, want 1", n)
	}
}

// --- the relay --------------------------------------------------------------------------

// fakeCaller hands each request to the writer's cluster handler, as the
// writer's node would, or fails, or answers what respond says.
type fakeCaller struct {
	h       http.Handler
	fail    error
	respond func(req *http.Request) *http.Response // when set, the answer
	mu      sync.Mutex
	seen    []string // method and request URI of every request it was handed
}

func (c *fakeCaller) DoWriter(req *http.Request) (*http.Response, error) {
	c.mu.Lock()
	c.seen = append(c.seen, req.Method+" "+req.URL.RequestURI())
	fail, respond := c.fail, c.respond
	c.mu.Unlock()
	if _, ok := req.Context().Deadline(); !ok {
		return nil, errors.New("the relay's request has no deadline")
	}
	if fail != nil {
		return nil, fail
	}
	if respond != nil {
		return respond(req), nil
	}
	rec := httptest.NewRecorder()
	c.h.ServeHTTP(rec, req)
	return rec.Result(), nil
}

func (c *fakeCaller) set(fn func(c *fakeCaller)) {
	c.mu.Lock()
	fn(c)
	c.mu.Unlock()
}

// quiet is a logger for the failures a test expects.
func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

// wireAnswer is an answer in the cluster's wire error shape, as a node's
// peer gate or route gives it.
func wireAnswer(status int, code string, hdr map[string]string) *http.Response {
	rec := httptest.NewRecorder()
	for k, v := range hdr {
		rec.Header().Set(k, v)
	}
	wire.WriteError(rec, status, code, "the node's own message")
	return rec.Result()
}

func (c *fakeCaller) calls() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.seen)
}

// The relay hands each operation to the writer's cluster prefix as it came
// (method, query, body) and the writer's answer back; an unknown
// operation and a body over 4 MiB are refused before anything is sent; a
// writer that does not answer is 503 NOT_READY.
func TestRelayPassesThrough(t *testing.T) {
	r := newRig(t)
	fc := &fakeCaller{h: r.w.Handler(ClusterPrefix)}
	srv := httptest.NewServer(NewRelay(fc, quiet()))
	t.Cleanup(srv.Close)
	at := func(method, op string, q url.Values, body []byte) answer {
		return doAt(t, r.cli, srv.URL+LocalPrefix+"/"+op+"?"+q.Encode(), method, body)
	}
	const k = "certificates/local/relay.test/relay.test.crt"
	if a := at("PUT", "store", key(k), []byte("relayed")); a.status != http.StatusNoContent {
		t.Fatalf("store = %d %s", a.status, a.body)
	}
	if b, _ := os.ReadFile(r.path(k)); string(b) != "relayed" {
		t.Errorf("the writer holds %q", b)
	}
	if m := r.marks.take(); !slices.Equal(m, []string{units.CaddyName(k)}) {
		t.Errorf("marks = %q", m)
	}
	if a := at("GET", "load", key(k), nil); a.status != http.StatusOK || string(a.body) != "relayed" {
		t.Errorf("load = %d %q", a.status, a.body)
	}
	if a := at("GET", "stat", key("nope"), nil); a.status != http.StatusNotFound || a.code() != "NOT_FOUND" {
		t.Errorf("stat of a missing key = %d %s", a.status, a.body)
	}
	if a := at("GET", "load", key("../x"), nil); a.status != http.StatusBadRequest || a.code() != "BAD_KEY" {
		t.Errorf("a bad key = %d %s", a.status, a.body)
	}
	tok := tokenOf(t, at("POST", "lock", url.Values{"name": {"n"}}, nil))
	if a := at("POST", "lock", url.Values{"name": {"n"}}, nil); a.status != http.StatusConflict || a.header.Get("Retry-After") != "1" || a.code() != "LOCKED" {
		t.Errorf("a second lock = %d %s Retry-After %q", a.status, a.body, a.header.Get("Retry-After"))
	}
	if a := at("POST", "unlock", url.Values{"name": {"n"}, "token": {tok}}, nil); a.status != http.StatusNoContent {
		t.Errorf("unlock = %d %s", a.status, a.body)
	}
	if a := at("POST", "delete", key("certificates"), nil); a.status != http.StatusNoContent {
		t.Errorf("delete = %d %s", a.status, a.body)
	}
	calls := fc.calls()
	want := "PUT " + ClusterPrefix + "/store?" + key(k).Encode()
	if len(calls) == 0 || calls[0] != want {
		t.Errorf("the first call = %q, want %q", calls, want)
	}

	// Refused before anything is sent.
	n := len(fc.calls())
	if a := at("GET", "list", key("x"), nil); a.status != http.StatusNotFound {
		t.Errorf("an unknown operation = %d", a.status)
	}
	if a := at("PUT", "store", key("big"), bytes.Repeat([]byte("x"), maxValue+1)); a.status != http.StatusRequestEntityTooLarge || a.code() != "TOO_LARGE" {
		t.Errorf("a value over 4 MiB = %d %s", a.status, a.body)
	}
	if len(fc.calls()) != n {
		t.Errorf("refused requests reached the writer: %q", fc.calls()[n:])
	}

	// A writer that does not answer.
	before := storetest.Take(t, r.dir, storetest.Options{})
	fc.set(func(c *fakeCaller) { c.fail = errors.New("dial tcp 127.0.0.1:1: connection refused") })
	for _, op := range []struct {
		method, op string
		q          url.Values
	}{{"PUT", "store", key("x")}, {"GET", "load", key("x")}, {"POST", "lock", url.Values{"name": {"n"}}}} {
		a := at(op.method, op.op, op.q, []byte("v"))
		if a.status != http.StatusServiceUnavailable || a.code() != "NOT_READY" {
			t.Errorf("%s with the writer down = %d %s, want 503 NOT_READY", op.op, a.status, a.body)
		}
		if strings.Contains(string(a.body), "127.0.0.1") || strings.Contains(string(a.body), "refused") {
			t.Errorf("the 503 tells the cause: %s", a.body)
		}
	}
	if d := storetest.Diff(before, storetest.Take(t, r.dir, storetest.Options{})); len(d) > 0 {
		t.Errorf("a failed relay changed the folder:\n%s", strings.Join(d, "\n"))
	}
}

// --- writes under the fence -----------------------------------------

// fencedRig is a rig whose writer asks fence under its lock, and whose
// waitHook tells the test when a store or a delete is about to take that
// lock. Both are set before the server starts.
func fencedRig(t *testing.T, fenced *atomic.Bool, waiting chan<- struct{}) *rig {
	t.Helper()
	r := &rig{dir: filepath.Join(t.TempDir(), "caddy"), marks: &marks{}, clock: newClock()}
	w, err := NewWriter(WriterOptions{Dir: r.dir, Mark: r.marks.mark, Now: r.clock.Now, Logger: quiet(),
		Fence: func() bool { return !fenced.Load() }})
	if err != nil {
		t.Fatal(err)
	}
	w.waitHook = func() {
		select {
		case waiting <- struct{}{}:
		default:
		}
	}
	r.w, r.cli = w, &http.Client{Timeout: 10 * time.Second}
	r.srv = httptest.NewServer(w.Handler(LocalPrefix))
	t.Cleanup(r.srv.Close)
	return r
}

// A store or a delete that passed the writer check and then waited for
// the writer's lock while the state came to name another writer is refused
// with 409 NOT_WRITER once it holds the lock: nothing is written, removed
// or journalled.
func TestFenceUnderTheLock(t *testing.T) {
	var fenced atomic.Bool
	waiting := make(chan struct{}, 1)
	r := fencedRig(t, &fenced, waiting)
	r.mustStore(t, "kept/kept.crt", "kept")
	r.marks.take()
	<-waiting // the store above passed the hook

	for _, c := range []struct {
		method, op, key string
		body            []byte
	}{
		{"PUT", "store", "new/new.crt", []byte("new")},
		{"POST", "delete", "kept", nil},
	} {
		fenced.Store(false)
		before := storetest.Take(t, r.dir, storetest.Options{})
		r.w.mu.Lock()
		got := make(chan answer, 1)
		u := r.srv.URL + LocalPrefix + "/" + c.op + "?" + key(c.key).Encode()
		go func() {
			a, err := tryDo(r.cli, u, c.method, c.body)
			if err != nil {
				a = answer{body: []byte(err.Error())}
			}
			got <- a
		}()
		select {
		case <-waiting:
		case <-time.After(10 * time.Second):
			r.w.mu.Unlock()
			t.Fatalf("%s never reached the writer's lock", c.op)
		}
		fenced.Store(true) // the state now names another writer
		r.w.mu.Unlock()
		var a answer
		select {
		case a = <-got:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never answered", c.op)
		}
		if a.status != http.StatusConflict || a.code() != "NOT_WRITER" {
			t.Errorf("%s after the state moved = %d %s, want 409 NOT_WRITER", c.op, a.status, a.body)
		}
		if d := storetest.Diff(before, storetest.Take(t, r.dir, storetest.Options{})); len(d) > 0 {
			t.Errorf("a fenced %s changed the folder:\n%s", c.op, strings.Join(d, "\n"))
		}
		if m := r.marks.take(); len(m) > 0 {
			t.Errorf("a fenced %s marked %q", c.op, m)
		}
	}
	// The control: with the fence open the same requests go through.
	fenced.Store(false)
	r.mustStore(t, "new/new.crt", "new")
	if a := r.do(t, "POST", "delete", key("kept"), nil); a.status != http.StatusNoContent {
		t.Errorf("delete with the fence open = %d %s", a.status, a.body)
	}
	if m := r.marks.take(); !slices.Equal(m, []string{"caddy/kept/kept.crt", "caddy/new/new.crt"}) {
		t.Errorf("marks with the fence open = %q", m)
	}
}

// An answer from the writer's node that is not the protocol's (a 409
// other than LOCKED or LOCK_LOST, the peer gate's 401 or 403) reaches the
// local Caddy as 503 NOT_READY; every other answer as it came.
func TestRelayMapsForeignRefusals(t *testing.T) {
	fc := &fakeCaller{}
	srv := httptest.NewServer(NewRelay(fc, quiet()))
	t.Cleanup(srv.Close)
	cli := &http.Client{Timeout: 10 * time.Second}
	for _, c := range []struct {
		name       string
		answer     func() *http.Response
		wantStatus int
		wantCode   string
		retryAfter string
	}{
		{"NOT_WRITER", func() *http.Response { return wireAnswer(409, "NOT_WRITER", nil) }, 503, "NOT_READY", ""},
		{"another 409", func() *http.Response { return wireAnswer(409, "SOMETHING_ELSE", nil) }, 503, "NOT_READY", ""},
		{"a 409 without the wire shape", func() *http.Response {
			rec := httptest.NewRecorder()
			rec.WriteHeader(409)
			io.WriteString(rec, "conflict")
			return rec.Result()
		}, 503, "NOT_READY", ""},
		{"a 409 too large to be the protocol's", func() *http.Response {
			rec := httptest.NewRecorder()
			rec.WriteHeader(409)
			io.WriteString(rec, `{"error":"LOCKED","message":"`+strings.Repeat("x", 64<<10)+`"}`)
			return rec.Result()
		}, 503, "NOT_READY", ""},
		{"the peer gate's 401", func() *http.Response { return wireAnswer(401, "CERTIFICATE_REQUIRED", nil) }, 503, "NOT_READY", ""},
		{"the peer gate's 403", func() *http.Response { return wireAnswer(403, "NOT_A_MEMBER", nil) }, 503, "NOT_READY", ""},
		{"LOCKED", func() *http.Response { return wireAnswer(409, "LOCKED", map[string]string{"Retry-After": "1"}) }, 409, "LOCKED", "1"},
		{"LOCK_LOST", func() *http.Response { return wireAnswer(409, "LOCK_LOST", nil) }, 409, "LOCK_LOST", ""},
		{"EXISTS", func() *http.Response { return wireAnswer(409, "EXISTS", nil) }, 409, "EXISTS", ""},
		{"the peer gate's 503", func() *http.Response { return wireAnswer(503, "STATE_UNAVAILABLE", nil) }, 503, "STATE_UNAVAILABLE", ""},
		{"BAD_KEY", func() *http.Response { return wireAnswer(400, "BAD_KEY", nil) }, 400, "BAD_KEY", ""},
		{"NOT_FOUND", func() *http.Response { return wireAnswer(404, "NOT_FOUND", nil) }, 404, "NOT_FOUND", ""},
	} {
		fc.set(func(f *fakeCaller) { f.respond = func(*http.Request) *http.Response { return c.answer() } })
		a := doAt(t, cli, srv.URL+LocalPrefix+"/lock?name=n", "POST", nil)
		if a.status != c.wantStatus || a.code() != c.wantCode {
			t.Errorf("%s = %d %s, want %d %s", c.name, a.status, a.body, c.wantStatus, c.wantCode)
		}
		if got := a.header.Get("Retry-After"); got != c.retryAfter {
			t.Errorf("%s: Retry-After %q, want %q", c.name, got, c.retryAfter)
		}
		if c.wantCode == "NOT_READY" && strings.Contains(string(a.body), "own message") {
			t.Errorf("%s: the node's own refusal reached Caddy: %s", c.name, a.body)
		}
	}
}

// rawPartial sends a store to addr whose Content-Length announces twice
// the bytes it sends, then closes its writing side, and returns the answer.
func rawPartial(t *testing.T, addr, target string) *http.Response {
	t.Helper()
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	conn.SetDeadline(time.Now().Add(10 * time.Second))
	half := strings.Repeat("v", 512)
	if _, err := fmt.Fprintf(conn, "PUT %s HTTP/1.1\r\nHost: storage.test\r\nContent-Length: %d\r\n\r\n%s", target, 2*len(half), half); err != nil {
		t.Fatal(err)
	}
	if err := conn.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to a value that broke off: %v", err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// A value that did not arrive whole is 503 INCOMPLETE_BODY, on the
// writer and through the relay: nothing is stored, no temp is left, nothing
// is marked, and the relay never calls the writer.
func TestIncompleteBody(t *testing.T) {
	r := newRig(t)
	resp := rawPartial(t, r.srv.Listener.Addr().String(), LocalPrefix+"/store?key=cut%2Fcut.crt")
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(b), "INCOMPLETE_BODY") {
		t.Errorf("the writer: a value that broke off = %d %s", resp.StatusCode, b)
	}
	if ents, _ := os.ReadDir(r.dir); len(ents) > 0 {
		t.Errorf("the writer stored something: %v", ents)
	}
	if m := r.marks.take(); len(m) > 0 {
		t.Errorf("the writer marked %q", m)
	}

	fc := &fakeCaller{h: r.w.Handler(ClusterPrefix)}
	srv := httptest.NewServer(NewRelay(fc, quiet()))
	t.Cleanup(srv.Close)
	resp = rawPartial(t, srv.Listener.Addr().String(), LocalPrefix+"/store?key=cut%2Fcut.crt")
	b, _ = io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(b), "INCOMPLETE_BODY") {
		t.Errorf("the relay: a value that broke off = %d %s", resp.StatusCode, b)
	}
	if calls := fc.calls(); len(calls) > 0 {
		t.Errorf("the relay called the writer: %q", calls)
	}
	if ents, _ := os.ReadDir(r.dir); len(ents) > 0 {
		t.Errorf("the relay's writer stored something: %v", ents)
	}
}

// A relay that fails logs one sanitised Warn line at most once a
// minute, with the failures since its last line counted by class (the
// writer unreachable, timed out, refused); never the key, a lock token, a
// name or other request text. A request the local Caddy gave up on is not
// the writer's failure and is not counted.
func TestRelayLogsFailures(t *testing.T) {
	var logs bytes.Buffer
	var mu sync.Mutex
	fc := &fakeCaller{}
	h := NewRelay(fc, slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil)))
	c := newClock()
	h.(*relay).now = c.Now
	lines := func() []string {
		mu.Lock()
		defer mu.Unlock()
		s := strings.TrimSpace(logs.String())
		if s == "" {
			return nil
		}
		return strings.Split(s, "\n")
	}
	call := func(target string) {
		t.Helper()
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", target, nil))
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("%s = %d, want 503", target, rec.Code)
		}
	}
	const secretKey = LocalPrefix + "/delete?key=secretname.test%2Fsecretname.test.crt"
	const secretToken = LocalPrefix + "/unlock?name=secretlockname&token=0123456789abcdef0123456789abcdef"

	fc.set(func(f *fakeCaller) {
		f.fail = &url.Error{Op: "Post", URL: "https://writer" + secretKey, Err: errors.New("dial tcp 127.0.0.1:1: connection refused")}
	})
	call(secretKey)
	if l := lines(); len(l) != 1 || !strings.Contains(l[0], "level=WARN") || !strings.Contains(l[0], "unreachable=1") {
		t.Fatalf("the first failure logged %q, want one Warn line with unreachable=1", l)
	}
	for range 4 {
		call(secretToken)
	}
	fc.set(func(f *fakeCaller) { f.fail = fmt.Errorf("x: %w", context.DeadlineExceeded) })
	call(secretKey)
	fc.set(func(f *fakeCaller) {
		f.fail = nil
		f.respond = func(*http.Request) *http.Response { return wireAnswer(409, "NOT_WRITER", nil) }
	})
	call(secretToken)
	call(secretToken)
	if l := lines(); len(l) != 1 {
		t.Fatalf("failures within the minute logged %d lines, want still 1:\n%s", len(l), strings.Join(l, "\n"))
	}
	// A request the module gave up on.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	fc.set(func(f *fakeCaller) { f.respond, f.fail = nil, context.Canceled })
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("POST", secretKey, nil).WithContext(ctx))

	c.add(time.Minute)
	fc.set(func(f *fakeCaller) { f.fail = errors.New("cluster: the writer answered in another cluster protocol") })
	call(secretKey)
	l := lines()
	if len(l) != 2 {
		t.Fatalf("after a minute, %d lines, want 2:\n%s", len(l), strings.Join(l, "\n"))
	}
	for _, want := range []string{"unreachable=5", "timeout=1", "refused=2"} {
		if !strings.Contains(l[1], want) {
			t.Errorf("the second line lacks %s: %s", want, l[1])
		}
	}
	all := strings.Join(l, "\n")
	for _, leak := range []string{"secretname", "secretlockname", "0123456789abcdef", "127.0.0.1", "/internal", "delete", "unlock", "another cluster protocol"} {
		if strings.Contains(all, leak) {
			t.Errorf("the log carries %q:\n%s", leak, all)
		}
	}
}

// --- deletes over the cluster link ---------------------------------------------------

// A delete that comes over the cluster link (a follower's relay, under
// ClusterPrefix) removes a folder only when it is empty on the writer: a
// follower's view of the folder is a stale copy and never removes the
// writer's files. A non-empty folder, one holding only a temp included, is
// 204 with nothing removed or marked, logged at Info by count at most once
// a minute, never by key. A file and an empty folder go as before, so
// certmagic's own flow (each file, then the emptied folder) still works.
// The writer's own Caddy (LocalPrefix) keeps os.RemoveAll's parity.
func TestPeerDeleteOfAFolderOnlyWhenEmpty(t *testing.T) {
	var logs bytes.Buffer
	var mu sync.Mutex
	r := &rig{dir: filepath.Join(t.TempDir(), "caddy"), marks: &marks{}, clock: newClock()}
	w, err := NewWriter(WriterOptions{Dir: r.dir, Mark: r.marks.mark, Now: r.clock.Now,
		Logger: slog.New(slog.NewTextHandler(lockedWriter{&mu, &logs}, nil))})
	if err != nil {
		t.Fatal(err)
	}
	r.w, r.cli = w, &http.Client{Timeout: 10 * time.Second}
	r.srv = httptest.NewServer(w.Handler(LocalPrefix))
	t.Cleanup(r.srv.Close)
	peer := httptest.NewServer(w.Handler(ClusterPrefix))
	t.Cleanup(peer.Close)
	peerDelete := func(k string) answer {
		t.Helper()
		return doAt(t, r.cli, peer.URL+ClusterPrefix+"/delete?"+key(k).Encode(), "POST", nil)
	}
	logLines := func() []string {
		mu.Lock()
		defer mu.Unlock()
		var out []string
		for _, l := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
			if strings.Contains(l, "level=INFO") {
				out = append(out, l)
			}
		}
		return out
	}

	const site = "certificates/acme.test/secretsite.test"
	files := []string{site + "/secretsite.test.crt", site + "/secretsite.test.key", site + "/secretsite.test.json"}
	for _, k := range files {
		r.mustStore(t, k, k)
	}
	if err := os.MkdirAll(r.path("tmponly"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(r.path("tmponly/"+units.CaddyTempPrefix+"0123456789abcdef"), []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.marks.take()
	before := storetest.Take(t, r.dir, storetest.Options{})
	for _, k := range []string{site, "certificates/acme.test", "certificates", "tmponly"} {
		if a := peerDelete(k); a.status != http.StatusNoContent {
			t.Errorf("a peer's delete of the non-empty folder %s = %d %s, want 204", k, a.status, a.body)
		}
	}
	if d := storetest.Diff(before, storetest.Take(t, r.dir, storetest.Options{})); len(d) > 0 {
		t.Errorf("a peer's delete of non-empty folders removed:\n%s", strings.Join(d, "\n"))
	}
	if m := r.marks.take(); len(m) > 0 {
		t.Errorf("a peer's refused folder delete marked %q", m)
	}
	if l := logLines(); len(l) != 1 || !strings.Contains(l[0], "count=1") {
		t.Errorf("four refusals within the minute logged %q, want one Info line with count=1", l)
	}

	// An empty folder goes; a file goes and is marked; then the folder it
	// emptied: certmagic's own order.
	if err := os.Mkdir(r.path("certificates/acme.test/empty.test"), 0o700); err != nil {
		t.Fatal(err)
	}
	if a := peerDelete("certificates/acme.test/empty.test"); a.status != http.StatusNoContent {
		t.Errorf("a peer's delete of an empty folder = %d %s", a.status, a.body)
	}
	if _, err := os.Lstat(r.path("certificates/acme.test/empty.test")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the empty folder is still there: %v", err)
	}
	for _, k := range files {
		if a := peerDelete(k); a.status != http.StatusNoContent {
			t.Errorf("a peer's delete of the file %s = %d %s", k, a.status, a.body)
		}
	}
	want := slices.Clone(files)
	for i := range want {
		want[i] = units.CaddyName(want[i])
	}
	sort.Strings(want)
	if m := r.marks.take(); !slices.Equal(m, want) {
		t.Errorf("the peer's file deletes marked %q, want %q", m, want)
	}
	if a := peerDelete(site); a.status != http.StatusNoContent {
		t.Errorf("a peer's delete of the emptied site folder = %d %s", a.status, a.body)
	}
	if _, err := os.Lstat(r.path(site)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the emptied site folder is still there: %v", err)
	}
	if m := r.marks.take(); len(m) > 0 {
		t.Errorf("a folder delete marked %q", m)
	}

	// A minute on, the next refusal writes the count since the last line.
	r.clock.add(time.Minute)
	if a := peerDelete("tmponly"); a.status != http.StatusNoContent {
		t.Errorf("a peer's delete of tmponly = %d", a.status)
	}
	l := logLines()
	if len(l) != 2 || !strings.Contains(l[1], "count=4") {
		t.Errorf("after a minute the Info lines are %q, want a second one with count=4", l)
	}
	if all := strings.Join(l, "\n"); strings.Contains(all, "secretsite") || strings.Contains(all, "acme.test") || strings.Contains(all, "tmponly") {
		t.Errorf("the log names a key:\n%s", all)
	}

	// The writer's own Caddy keeps os.RemoveAll's parity: the whole tree.
	r.mustStore(t, "ocsp/a/one", "1")
	r.mustStore(t, "ocsp/b/two", "2")
	r.marks.take()
	if a := r.do(t, "POST", "delete", key("ocsp"), nil); a.status != http.StatusNoContent {
		t.Fatalf("a local delete of a non-empty folder = %d %s", a.status, a.body)
	}
	if _, err := os.Lstat(r.path("ocsp")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a local delete left the tree: %v", err)
	}
	if m := r.marks.take(); !slices.Equal(m, []string{"caddy/ocsp/a/one", "caddy/ocsp/b/two"}) {
		t.Errorf("a local tree delete marked %q", m)
	}
	if _, err := os.Lstat(r.path("tmponly")); err != nil {
		t.Errorf("tmponly went: %v", err)
	}
}

// --- the cluster's local CA ------------------------------------------------------------------

// A follower's store never replaces the root of the cluster's local CA: its
// store, over the cluster link, of a CA's root.crt or root.key that the
// writer holds (a file, a folder, a link) is 409 EXISTS, and nothing is
// written, made or marked; the answer names no key. Something on the way to
// a root file that is no real folder is 500, and nothing is written. The
// first store of a missing root file goes through. A CA's intermediate is
// replaced over the cluster link like any other key: every node renews its
// own, from the stored root. Through a follower's relay the refusal reaches
// the module as it came. The writer's own Caddy (LocalPrefix) keeps
// FileStorage's parity: its store replaces a root file. Two followers
// storing one missing root file at once: the first wins, the second is
// refused, the check and the write being one turn.
func TestPeerCannotOverwriteThePKIRoot(t *testing.T) {
	const (
		rootCrt  = "pki/authorities/local/root.crt"
		rootKey  = "pki/authorities/local/root.key"
		interCrt = "pki/authorities/local/intermediate.crt"
		interKey = "pki/authorities/local/intermediate.key"
		held     = "pki/authorities/held/root.key" // a folder, not a file
		missing  = "pki/authorities/other/root.crt"
		cert     = "certificates/local/example.test/example.test.crt"
	)
	r := newRig(t)
	p := r.peer(t)
	r.mustStore(t, rootCrt, "the writer's root")
	r.mustStore(t, rootKey, "the writer's root key")
	r.mustStore(t, interCrt, "the writer's intermediate")
	r.mustStore(t, interKey, "the writer's intermediate key")
	if err := os.MkdirAll(r.path(held), 0o700); err != nil {
		t.Fatal(err)
	}
	r.marks.take()

	before := storetest.Take(t, r.dir, storetest.Options{})
	for _, k := range []string{rootCrt, rootKey, held} {
		a := p.store(t, k, "a follower's own")
		if a.status != http.StatusConflict || a.code() != "EXISTS" {
			t.Errorf("a peer's store of %s which the writer holds = %d %s, want 409 EXISTS", k, a.status, a.body)
		}
		for _, part := range []string{"pki/", "authorities", "root", "intermediate"} {
			if strings.Contains(string(a.body), part) {
				t.Errorf("the refusal names the key (%s): %s", part, a.body)
			}
		}
	}
	if d := storetest.Diff(before, storetest.Take(t, r.dir, storetest.Options{})); len(d) > 0 {
		t.Errorf("a refused peer store changed the folder:\n%s", strings.Join(d, "\n"))
	}
	if m := r.marks.take(); len(m) > 0 {
		t.Errorf("a refused peer store marked %q", m)
	}

	// A follower renews its own intermediate: it replaces the writer's.
	for _, k := range []string{interCrt, interKey} {
		if a := p.store(t, k, "renewed by a follower"); a.status != http.StatusNoContent {
			t.Errorf("a peer's store of %s which the writer holds = %d %s, want 204", k, a.status, a.body)
		}
		if b, err := os.ReadFile(r.path(k)); err != nil || string(b) != "renewed by a follower" {
			t.Errorf("after a peer's store of %s the writer holds %q, %v", k, b, err)
		}
	}
	if m := r.marks.take(); !slices.Equal(m, []string{units.CaddyName(interCrt), units.CaddyName(interKey)}) {
		t.Errorf("a peer's intermediate stores marked %q", m)
	}

	// The first store of a missing root file goes through; then it is held.
	if a := p.store(t, missing, "a follower's first"); a.status != http.StatusNoContent {
		t.Errorf("a peer's first store of %s = %d %s, want 204", missing, a.status, a.body)
	}
	if b, err := os.ReadFile(r.path(missing)); err != nil || string(b) != "a follower's first" {
		t.Errorf("the writer holds %q, %v", b, err)
	}
	if m := r.marks.take(); !slices.Equal(m, []string{units.CaddyName(missing)}) {
		t.Errorf("the first store marked %q", m)
	}
	if a := p.store(t, missing, "a second follower's"); a.status != http.StatusConflict || a.code() != "EXISTS" {
		t.Errorf("a peer's second store of %s = %d %s, want 409 EXISTS", missing, a.status, a.body)
	}

	// Any other key is replaced over the cluster link, as before.
	p.mustStore(t, cert, "pem one")
	p.mustStore(t, cert, "pem two")
	if b, _ := os.ReadFile(r.path(cert)); string(b) != "pem two" {
		t.Errorf("a peer's second store of a certificate left %q", b)
	}

	// Through a follower's relay: the refusal, and an intermediate's store.
	fc := &fakeCaller{h: r.w.Handler(ClusterPrefix)}
	relay := httptest.NewServer(NewRelay(fc, quiet()))
	t.Cleanup(relay.Close)
	if a := doAt(t, r.cli, relay.URL+LocalPrefix+"/store?"+key(rootKey).Encode(), "PUT", []byte("relayed")); a.status != http.StatusConflict || a.code() != "EXISTS" {
		t.Errorf("a store of %s through a follower's relay = %d %s, want 409 EXISTS", rootKey, a.status, a.body)
	}
	if a := doAt(t, r.cli, relay.URL+LocalPrefix+"/store?"+key(interCrt).Encode(), "PUT", []byte("relayed")); a.status != http.StatusNoContent {
		t.Errorf("a store of %s through a follower's relay = %d %s, want 204", interCrt, a.status, a.body)
	}

	// The writer's own Caddy keeps FileStorage's parity.
	r.marks.take()
	for _, k := range []string{rootCrt, rootKey} {
		r.mustStore(t, k, "renewed by the writer")
		if b, _ := os.ReadFile(r.path(k)); string(b) != "renewed by the writer" {
			t.Errorf("the writer's own store of %s left %q", k, b)
		}
	}
	if m := r.marks.take(); !slices.Equal(m, []string{units.CaddyName(rootCrt), units.CaddyName(rootKey)}) {
		t.Errorf("the writer's own stores marked %q", m)
	}

	t.Run("two followers at once", func(t *testing.T) {
		var fenced atomic.Bool
		waiting := make(chan struct{}, 2)
		r := fencedRig(t, &fenced, waiting)
		p := r.peer(t)
		const k = "pki/authorities/local/root.crt"
		u := p.srv.URL + ClusterPrefix + "/store?" + key(k).Encode()
		r.w.mu.Lock()
		got := make(chan answer, 2)
		for _, v := range []string{"one", "two"} {
			go func() {
				a, err := tryDo(r.cli, u, "PUT", []byte(v))
				if err != nil {
					a = answer{body: []byte(err.Error())}
				}
				a.header = http.Header{"Sent": {v}}
				got <- a
			}()
		}
		for range 2 {
			select {
			case <-waiting:
			case <-time.After(30 * time.Second):
				r.w.mu.Unlock()
				t.Fatal("the two stores never reached the writer's lock")
			}
		}
		r.w.mu.Unlock()
		var won, refused []string
		for range 2 {
			select {
			case a := <-got:
				switch {
				case a.status == http.StatusNoContent:
					won = append(won, a.header.Get("Sent"))
				case a.status == http.StatusConflict && a.code() == "EXISTS":
					refused = append(refused, a.header.Get("Sent"))
				default:
					t.Errorf("a store = %d %s", a.status, a.body)
				}
			case <-time.After(30 * time.Second):
				t.Fatal("a store never answered")
			}
		}
		if len(won) != 1 || len(refused) != 1 {
			t.Fatalf("stored %q, refused %q; want one each", won, refused)
		}
		if b, _ := os.ReadFile(r.path(k)); string(b) != won[0] {
			t.Errorf("the writer holds %q, want the first store's %q", b, won[0])
		}
	})

	// A link at a root file is held, and never followed; a link on the way
	// to one is no real folder. Neither store writes anything, here or where
	// the link points.
	t.Run("a link at a root file or on the way to one", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("symlinks: unix only")
		}
		const (
			atLink  = "pki/authorities/linked/root.key" // a link to a file outside
			viaLink = "pki/authorities/via/root.key"    // its CA folder is a link to a folder outside
		)
		r := newRig(t)
		p := r.peer(t)
		outside := t.TempDir()
		if err := os.WriteFile(filepath.Join(outside, "root.key"), []byte("outside"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Dir(r.path(atLink)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(outside, "root.key"), r.path(atLink)); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(outside, r.path(path.Dir(viaLink))); err != nil {
			t.Fatal(err)
		}
		r.marks.take()
		before := storetest.Take(t, r.dir, storetest.Options{})
		outBefore := storetest.Take(t, outside, storetest.Options{})

		if a := p.store(t, atLink, "a follower's own"); a.status != http.StatusConflict || a.code() != "EXISTS" {
			t.Errorf("a peer's store onto the link at %s = %d %s, want 409 EXISTS", atLink, a.status, a.body)
		}
		if a := p.store(t, viaLink, "a follower's own"); a.status != http.StatusInternalServerError || a.code() != "INTERNAL" {
			t.Errorf("a peer's store of %s through a linked folder = %d %s, want 500 INTERNAL", viaLink, a.status, a.body)
		}
		if d := storetest.Diff(before, storetest.Take(t, r.dir, storetest.Options{})); len(d) > 0 {
			t.Errorf("a refused peer store changed the folder:\n%s", strings.Join(d, "\n"))
		}
		if d := storetest.Diff(outBefore, storetest.Take(t, outside, storetest.Options{})); len(d) > 0 {
			t.Errorf("a refused peer store changed a link's target:\n%s", strings.Join(d, "\n"))
		}
		if m := r.marks.take(); len(m) > 0 {
			t.Errorf("a refused peer store marked %q", m)
		}
	})
}

// A switchover's freeze: Quiesce returns only once a store that
// holds the writer's lock has finished, its mark included, so the journal
// the freeze then seals holds it; with the fence shut, a store after it is
// refused and marks nothing.
func TestQuiesceWaitsForAStore(t *testing.T) {
	var shut atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	ms := &marks{}
	w, err := NewWriter(WriterOptions{Dir: filepath.Join(t.TempDir(), "caddy"), Logger: quiet(),
		Fence: func() bool { return !shut.Load() },
		Mark: func(key string) {
			if key == "slow.crt" {
				close(entered)
				<-release
			}
			ms.mark(key)
		}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(w.Handler(LocalPrefix))
	t.Cleanup(srv.Close)
	cli := &http.Client{Timeout: 10 * time.Second}
	stored := make(chan answer, 1)
	go func() {
		a, err := tryDo(cli, srv.URL+LocalPrefix+"/store?"+key("slow.crt").Encode(), "PUT", []byte("slow"))
		if err != nil {
			a = answer{body: []byte(err.Error())}
		}
		stored <- a
	}()
	select {
	case <-entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the store never reached its mark")
	}
	quiesced := make(chan struct{})
	go func() { w.Quiesce(); close(quiesced) }()
	select {
	case <-quiesced:
		t.Fatal("Quiesce returned while a store held the lock")
	case <-time.After(200 * time.Millisecond):
	}
	shut.Store(true) // the freeze: Writer() is false from holding on
	close(release)
	select {
	case <-quiesced:
	case <-time.After(10 * time.Second):
		t.Fatal("Quiesce never returned")
	}
	if m := ms.take(); !slices.Equal(m, []string{"caddy/slow.crt"}) {
		t.Errorf("marks when Quiesce returned = %q", m)
	}
	if a := <-stored; a.status != http.StatusNoContent {
		t.Errorf("the store = %d %s", a.status, a.body)
	}
	a, err := tryDo(cli, srv.URL+LocalPrefix+"/store?"+key("late.crt").Encode(), "PUT", []byte("late"))
	if err != nil || a.status != http.StatusConflict || a.code() != "NOT_WRITER" {
		t.Errorf("a store after the freeze = %d %s %v", a.status, a.body, err)
	}
	if m := ms.take(); len(m) != 0 {
		t.Errorf("a store after the freeze marked %q", m)
	}
}
