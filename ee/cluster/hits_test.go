//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// hitsBound is how long any one call of these tests may take.
const hitsBound = 10 * time.Second

// hitsCall is one AcceptHits call the fake host saw.
type hitsCall struct {
	peer  string
	batch []byte
}

// fakeHits is a writer's ext.HitsHost: it records every batch with the peer
// that sent it, and every date asked, and answers what the test set.
type fakeHits struct {
	mu      sync.Mutex
	got     []hitsCall
	dates   []string
	err     error  // AcceptHits's answer
	salt    []byte // Salt's answer
	saltErr error
}

func (h *fakeHits) AcceptHits(peer string, batch []byte) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.got = append(h.got, hitsCall{peer, bytes.Clone(batch)})
	return h.err
}

func (h *fakeHits) Salt(date string) ([]byte, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dates = append(h.dates, date)
	if h.saltErr != nil {
		return nil, h.saltErr
	}
	return bytes.Clone(h.salt), nil
}

func (h *fakeHits) set(fn func(h *fakeHits)) {
	h.mu.Lock()
	defer h.mu.Unlock()
	fn(h)
}

// calls returns the batches so far and forgets them.
func (h *fakeHits) calls() []hitsCall {
	h.mu.Lock()
	defer h.mu.Unlock()
	c := h.got
	h.got = nil
	return c
}

// asked returns the dates asked so far and forgets them.
func (h *fakeHits) asked() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.dates
	h.dates = nil
	return d
}

// hitsPair is a writer and a follower joined to it, each logging into a
// buffer; attach hands the writer host, as the provider's Init does. Neither
// polls again after its first round, so nothing else writes their folders.
func hitsPair(t *testing.T, host ext.HitsHost) (w, f *testNode) {
	t.Helper()
	wlog, flog := &syncBuf{}, &syncBuf{}
	debug := &slog.HandlerOptions{Level: slog.LevelDebug}
	w = newWriter(t, "node-a", Options{PollEvery: time.Hour, Logger: slog.New(slog.NewTextHandler(wlog, debug))})
	w.logs = wlog
	f = joinNode(t, w, "node-b", "auto", Options{PollEvery: time.Hour, Logger: slog.New(slog.NewTextHandler(flog, debug))})
	f.logs = flog
	if host != nil {
		w.node.AttachHits(host)
	}
	return w, f
}

func hitsCtx(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), hitsBound)
	t.Cleanup(cancel)
	return ctx
}

// A follower's batch reaches the writer's host whole, with the follower's
// node id as the peer, and the follower hears nil.
func TestHitsRouteDelivers(t *testing.T) {
	host := &fakeHits{}
	_, f := hitsPair(t, host)
	for _, b := range [][]byte{
		[]byte(`{"boot":"b1","seq":1,"views":{"x":1}}`),
		[]byte(`{"boot":"b1","seq":2}`),
	} {
		if err := f.node.SendHits(hitsCtx(t), b); err != nil {
			t.Fatalf("SendHits = %v", err)
		}
		got := host.calls()
		if len(got) != 1 || got[0].peer != f.node.Self().NodeID || !bytes.Equal(got[0].batch, b) {
			t.Fatalf("the host got %+v, want (%s, %q)", got, f.node.Self().NodeID, b)
		}
	}
}

// Until the provider attaches the host, both routes answer 503 NOT_READY: an
// error the follower retries, never a refusal of the batch.
func TestHitsRouteNotReady(t *testing.T) {
	host := &fakeHits{salt: bytes.Repeat([]byte{7}, 32)}
	w, f := hitsPair(t, nil)
	err := f.node.SendHits(hitsCtx(t), []byte(`{"boot":"b1","seq":1}`))
	if err == nil || errors.Is(err, ext.ErrBadBatch) {
		t.Fatalf("SendHits before AttachHits = %v, want an error that is not ErrBadBatch", err)
	}
	if pe := peerCode(t, err); pe.Status != http.StatusServiceUnavailable || pe.Code != codeNotReady {
		t.Errorf("SendHits before AttachHits: %d %s, want 503 NOT_READY", pe.Status, pe.Code)
	}
	if _, err := f.node.HitsSalt(hitsCtx(t), saltToday()); err == nil {
		t.Fatal("HitsSalt before AttachHits answered a salt")
	} else if pe := peerCode(t, err); pe.Status != http.StatusServiceUnavailable || pe.Code != codeNotReady {
		t.Errorf("HitsSalt before AttachHits: %d %s, want 503 NOT_READY", pe.Status, pe.Code)
	}

	w.node.AttachHits(host)
	if err := f.node.SendHits(hitsCtx(t), []byte(`{"boot":"b1","seq":1}`)); err != nil {
		t.Fatalf("SendHits after AttachHits = %v", err)
	}
	if got := host.calls(); len(got) != 1 {
		t.Fatalf("the host got %d batches, want the one sent after AttachHits", len(got))
	}
}

// A batch the host refuses (ext.ErrBadBatch) is an error wrapping
// ext.ErrBadBatch on the follower, which drops it; any other failure of the
// host is retried. Neither the host's reason nor the batch reaches the
// follower's error or either node's log.
func TestHitsRouteBadBatch(t *testing.T) {
	const reason, content = "line 3: reason-from-the-batch", "content-of-the-batch"
	host := &fakeHits{}
	w, f := hitsPair(t, host)
	batch := []byte(`{"boot":"b1","seq":1,"lines":[{"v":"` + content + `"}]}`)
	for _, c := range []struct {
		name string
		err  error
		bad  bool
	}{
		{"refused", fmt.Errorf("%w: %s", ext.ErrBadBatch, reason), true},
		{"failed", fmt.Errorf("the host failed: %s", reason), false},
	} {
		t.Run(c.name, func(t *testing.T) {
			host.set(func(h *fakeHits) { h.err = c.err })
			err := f.node.SendHits(hitsCtx(t), batch)
			if err == nil || errors.Is(err, ext.ErrBadBatch) != c.bad {
				t.Fatalf("SendHits = %v, want an error, ErrBadBatch %v", err, c.bad)
			}
			if strings.Contains(err.Error(), "reason-from") || strings.Contains(err.Error(), content) {
				t.Errorf("the follower's error %q carries the host's reason or the batch", err)
			}
			if got := host.calls(); len(got) != 1 {
				t.Fatalf("the host got %d batches, want 1", len(got))
			}
		})
	}
	for name, logs := range map[string]*syncBuf{"writer": w.logs, "follower": f.logs} {
		if l := logs.String(); strings.Contains(l, content) || strings.Contains(l, "reason-from") {
			t.Errorf("the %s's log carries the batch or the host's reason:\n%s", name, l)
		}
	}
}

// countRoundTrips counts every request n's own client sends from now on.
// Call it before the client is used concurrently: the node's first poll is
// over once startNode returned, and these tests poll once an hour.
func countRoundTrips(n *Node) *atomic.Int32 {
	var trips atomic.Int32
	inner := n.cli.http.Transport
	n.cli.http.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		trips.Add(1)
		return inner.RoundTrip(r)
	})
	return &trips
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// A batch is read up to maxHitsBody, never more: one byte over is 413
// TOO_LARGE at the writer, whether its length is declared or not, and the
// host never sees it. The follower's SendHits holds a batch to the same
// bound: one over it is refused before anything is sent, as a batch to drop
// (ext.ErrBadBatch), since the writer would refuse those bytes every time.
// A batch of exactly maxHitsBody arrives.
func TestHitsBodyBound(t *testing.T) {
	if maxHitsBody != 4<<20 {
		t.Fatalf("maxHitsBody = %d, want 4 MiB", maxHitsBody)
	}
	host := &fakeHits{}
	w, f := hitsPair(t, host)
	full := bytes.Repeat([]byte{'a'}, maxHitsBody)
	over := append(bytes.Clone(full), 'a')

	t.Run("over the link", func(t *testing.T) {
		trips := countRoundTrips(f.node)
		err := f.node.SendHits(hitsCtx(t), over)
		if !errors.Is(err, ext.ErrBadBatch) {
			t.Fatalf("SendHits of 4 MiB + 1 = %v, want an error wrapping ErrBadBatch", err)
		}
		if n := trips.Load(); n != 0 {
			t.Fatalf("SendHits of 4 MiB + 1 sent %d requests, want none", n)
		}
		if got := host.calls(); len(got) != 0 {
			t.Fatalf("the host got %d batches of 4 MiB + 1", len(got))
		}
		if err := f.node.SendHits(hitsCtx(t), full); err != nil {
			t.Fatalf("SendHits of 4 MiB = %v", err)
		}
		if n := trips.Load(); n != 1 {
			t.Fatalf("SendHits of 4 MiB sent %d requests, want 1", n)
		}
		if got := host.calls(); len(got) != 1 || len(got[0].batch) != maxHitsBody {
			t.Fatalf("the host got %d batches, want the 4 MiB one", len(got))
		}
	})

	// A declared length over the bound is refused before a byte is read; an
	// undeclared one when the bound is passed.
	for _, c := range []struct {
		name     string
		length   int64
		mostRead int
	}{
		{"declared", int64(len(over)), 0},
		{"chunked", -1, maxHitsBody + 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			body := &countingReader{r: bytes.NewReader(over)}
			r := httptest.NewRequest(http.MethodPost, HitsPath, body)
			r.ContentLength = c.length
			r = r.WithContext(context.WithValue(r.Context(), peerKey{}, NodeEntry{ID: f.node.Self().NodeID}))
			rec := httptest.NewRecorder()
			w.node.serveHits(rec, r)
			if code := errCode(t, rec.Result()); rec.Code != http.StatusRequestEntityTooLarge || code != "TOO_LARGE" {
				t.Errorf("answered %d %s, want 413 TOO_LARGE", rec.Code, code)
			}
			if body.n > c.mostRead {
				t.Errorf("the writer read %d bytes of the body, want at most %d", body.n, c.mostRead)
			}
			if got := host.calls(); len(got) != 0 {
				t.Errorf("the host got %d batches", len(got))
			}
		})
	}
}

// countingReader counts the bytes read through it.
type countingReader struct {
	r io.Reader
	n int
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += n
	return n, err
}

// truncatedBody is a request body that breaks off after n bytes, as one
// whose connection broke or whose read deadline passed.
type truncatedBody struct {
	r io.ReadCloser
	n int
}

func (b *truncatedBody) Read(p []byte) (int, error) {
	if b.n <= 0 {
		return 0, io.ErrUnexpectedEOF
	}
	if len(p) > b.n {
		p = p[:b.n]
	}
	n, err := b.r.Read(p)
	b.n -= n
	return n, err
}

func (b *truncatedBody) Close() error { return b.r.Close() }

// A body that did not arrive whole is a transport failure, never a refused
// batch: the writer answers 503 INCOMPLETE_BODY without asking
// the host, and the follower's error does not wrap ext.ErrBadBatch, so its
// queue sends the same (boot, seq) again. A route for the writer's own host
// name, more specific than the hits route, breaks the body off before the
// real handler reads it.
func TestHitsIncompleteBody(t *testing.T) {
	host := &fakeHits{}
	w, f := hitsPair(t, host)
	w.node.Handle("POST "+pki.ServerName(w.node.Self().NodeID)+HitsPath, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		r.Body = &truncatedBody{r: r.Body, n: 8}
		w.node.serveHits(rw, r)
	}))
	err := f.node.SendHits(hitsCtx(t), []byte(`{"boot":"b1","seq":1,"views":{"x":1}}`))
	if err == nil || errors.Is(err, ext.ErrBadBatch) {
		t.Fatalf("SendHits of a body that broke off = %v, want an error that is not ErrBadBatch", err)
	}
	if pe := peerCode(t, err); pe.Status != http.StatusServiceUnavailable || pe.Code != "INCOMPLETE_BODY" {
		t.Errorf("SendHits of a body that broke off: %d %s, want 503 INCOMPLETE_BODY", pe.Status, pe.Code)
	}
	if got := host.calls(); len(got) != 0 {
		t.Errorf("the host got %d batches", len(got))
	}
}

// Both routes sit behind the peer gate: no certificate is 401, a removed
// member's is 403, and neither reaches the host.
func TestHitsRoutesPeerGate(t *testing.T) {
	host := &fakeHits{salt: bytes.Repeat([]byte{7}, 32)}
	w, _ := hitsPair(t, host)
	_, removed := listMember(t, w, "node-x", "")
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error {
		for i, e := range s.Nodes {
			if e.ID == removed.NodeID {
				s.Nodes = append(s.Nodes[:i], s.Nodes[i+1:]...)
				return nil
			}
		}
		return errors.New("node-x is not listed")
	}); err != nil {
		t.Fatal(err)
	}
	cert := removed.TLSCertificate(nil)
	for _, route := range []struct {
		method, path string
		body         string
	}{
		{http.MethodPost, HitsPath, `{"boot":"b1","seq":1}`},
		{http.MethodGet, SaltPath + "?date=" + saltToday(), ""},
	} {
		for _, c := range []struct {
			name   string
			cert   *tls.Certificate
			status int
			code   string
		}{
			{"no certificate", nil, http.StatusUnauthorized, "CERTIFICATE_REQUIRED"},
			{"a removed node's certificate", &cert, http.StatusForbidden, "NOT_A_MEMBER"},
		} {
			t.Run(route.method+" "+c.name, func(t *testing.T) {
				cli := rawClient(w, tlsFor(t, w, c.cert))
				cli.Timeout = hitsBound
				t.Cleanup(cli.CloseIdleConnections)
				req, _ := http.NewRequest(route.method, "https://x.invalid"+route.path, strings.NewReader(route.body))
				resp, err := cli.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				if code := errCode(t, resp); resp.StatusCode != c.status || code != c.code {
					t.Errorf("answered %d %s, want %d %s", resp.StatusCode, code, c.status, c.code)
				}
			})
		}
	}
	if c, d := host.calls(), host.asked(); len(c) != 0 || len(d) != 0 {
		t.Errorf("the host was asked: %d batches, dates %q", len(c), d)
	}
}

// saltToday is today's date (UTC), which the salt route answers until UTC
// midnight is a day past; tests that cross one midnight still pass.
func saltToday() string { return time.Now().UTC().Format(saltDateLayout) }

// saltLeaks names every shape of salt that log holds: the raw bytes, hex,
// slog's TextHandler (a []byte as strconv.Quote), fmt's %v (decimals),
// base64 (slog's JSONHandler).
func saltLeaks(log string, salt []byte) []string {
	shapes := map[string]string{
		"raw":     string(salt),
		"hex":     hex.EncodeToString(salt),
		"quoted":  strings.Trim(strconv.Quote(string(salt)), `"`),
		"decimal": strings.Trim(fmt.Sprint(salt), "[]"),
		"base64":  base64.StdEncoding.EncodeToString(salt),
	}
	var found []string
	for name, s := range shapes {
		if strings.Contains(log, s) {
			found = append(found, name)
		}
	}
	slices.Sort(found)
	return found
}

// The leak check finds a salt logged in each way a log line could carry it,
// and nothing in a line without it.
func TestSaltLeaksSeesEveryShape(t *testing.T) {
	salt := make([]byte, 32)
	rand.Read(salt)
	for name, write := range map[string]func(*slog.Logger){
		"slog text":  func(l *slog.Logger) { l.Info("x", "salt", salt) },
		"%v":         func(l *slog.Logger) { l.Info(fmt.Sprintf("x %v", salt)) },
		"%x":         func(l *slog.Logger) { l.Info(fmt.Sprintf("x %x", salt)) },
		"raw string": func(l *slog.Logger) { l.Info("x", "salt", string(salt)) },
		"slog json":  nil,
	} {
		var buf bytes.Buffer
		l := slog.New(slog.NewTextHandler(&buf, nil))
		if write == nil {
			l = slog.New(slog.NewJSONHandler(&buf, nil))
			write = func(l *slog.Logger) { l.Info("x", "salt", salt) }
		}
		write(l)
		if found := saltLeaks(buf.String(), salt); len(found) == 0 {
			t.Errorf("%s: saltLeaks finds no salt in %q", name, buf.String())
		}
	}
	if found := saltLeaks(`level=INFO msg="a salt was asked" peer=node-b bytes=32`, salt); len(found) != 0 {
		t.Errorf("saltLeaks finds %v in a line without the salt", found)
	}
}

// The salt route hands the follower the host's 32 bytes, never cached. 404
// NO_SALT: the host's ErrNoSalt, and before the host is asked a date that is
// not YYYY-MM-DD or not UTC yesterday..tomorrow by the writer's clock. 500
// INTERNAL: any other host failure, and an answer that is not a salt. The
// follower keeps the salt in memory only: its folder is byte for byte as it
// was, and neither node logs it in any shape.
func TestSaltRoute(t *testing.T) {
	salt := make([]byte, 32)
	rand.Read(salt)
	host := &fakeHits{salt: salt}
	w, f := hitsPair(t, host)
	before := treeSnapshot(t, f.dir)
	today := saltToday()

	got, err := f.node.HitsSalt(hitsCtx(t), today)
	if err != nil || !bytes.Equal(got, salt) {
		t.Fatalf("HitsSalt = %x, %v; want the host's %x", got, err, salt)
	}
	if d := host.asked(); len(d) != 1 || d[0] != today {
		t.Fatalf("the host was asked %q, want %s", d, today)
	}

	t.Run("the answer", func(t *testing.T) {
		req, _ := http.NewRequestWithContext(hitsCtx(t), http.MethodGet, NodeURL(w.node.Self().NodeID, SaltPath+"?date="+today), nil)
		resp, err := f.node.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, salt) {
			t.Fatalf("answered %d with %d bytes, want 200 with the salt", resp.StatusCode, len(body))
		}
		if ct, cc := resp.Header.Get("Content-Type"), resp.Header.Get("Cache-Control"); ct != "application/octet-stream" || cc != "no-store" {
			t.Errorf("Content-Type %q, Cache-Control %q; want application/octet-stream, no-store", ct, cc)
		}
		host.asked()
	})

	for _, c := range []struct {
		name   string
		err    error
		status int
		code   string
	}{
		{"the host makes no salt", fmt.Errorf("httpapi: no salt is made for that date: %w", analytics.ErrNoSalt), http.StatusNotFound, "NO_SALT"},
		{"the host fails", errors.New("the salt store failed"), http.StatusInternalServerError, "INTERNAL"},
	} {
		t.Run(c.name, func(t *testing.T) {
			host.set(func(h *fakeHits) { h.saltErr = c.err })
			t.Cleanup(func() { host.set(func(h *fakeHits) { h.saltErr = nil }) })
			got, err := f.node.HitsSalt(hitsCtx(t), today)
			if err == nil || got != nil {
				t.Fatalf("HitsSalt = %x, %v; want an error", got, err)
			}
			if pe := peerCode(t, err); pe.Status != c.status || pe.Code != c.code {
				t.Errorf("HitsSalt: %d %s, want %d %s", pe.Status, pe.Code, c.status, c.code)
			}
			if d := host.asked(); len(d) != 1 {
				t.Errorf("the host was asked %q, want once", d)
			}
		})
	}

	// The window holds whatever the host does: a date the route makes no
	// salt for never reaches it. Three days either side stays outside even
	// if UTC midnight passes during the test.
	t.Run("dates the writer makes no salt for", func(t *testing.T) {
		now := time.Now().UTC()
		for _, date := range []string{
			"", "x", "2026-1-1", "20261112", today + "T00:00:00Z", today + " ", " " + today, "2026-02-30",
			now.AddDate(0, 0, -3).Format(saltDateLayout), now.AddDate(0, 0, 3).Format(saltDateLayout),
			"2000-01-01", "9999-12-31",
		} {
			got, err := f.node.HitsSalt(hitsCtx(t), date)
			if err == nil || got != nil {
				t.Fatalf("HitsSalt(%q) = %x, %v; want an error", date, got, err)
			}
			if pe := peerCode(t, err); pe.Status != http.StatusNotFound || pe.Code != "NO_SALT" {
				t.Errorf("HitsSalt(%q): %d %s, want 404 NO_SALT", date, pe.Status, pe.Code)
			}
		}
		if d := host.asked(); len(d) != 0 {
			t.Errorf("the host was asked %q", d)
		}
	})

	// The writer hands out nothing that is not a salt.
	t.Run("the host's answer is not a salt", func(t *testing.T) {
		for _, b := range [][]byte{nil, salt[:31], append(bytes.Clone(salt), 0)} {
			host.set(func(h *fakeHits) { h.salt = b })
			got, err := f.node.HitsSalt(hitsCtx(t), today)
			if err == nil || got != nil {
				t.Fatalf("HitsSalt of a %d-byte salt = %x, %v; want an error", len(b), got, err)
			}
			if pe := peerCode(t, err); pe.Status != http.StatusInternalServerError || pe.Code != "INTERNAL" {
				t.Errorf("HitsSalt of a %d-byte salt: %d %s, want 500 INTERNAL", len(b), pe.Status, pe.Code)
			}
		}
		host.set(func(h *fakeHits) { h.salt = salt })
	})

	// The follower takes nothing that is not a salt. A route for the writer's
	// own host name is more specific than the salt route, and stands in for
	// a writer that answers 200 with something else; it shadows the salt
	// route for the rest of this test.
	t.Run("the writer's answer is not a salt", func(t *testing.T) {
		// Both ends of size are bounded: a request that never reaches
		// this route fails the test, it does not hang it.
		size := make(chan int, 1)
		w.node.Handle("GET "+pki.ServerName(w.node.Self().NodeID)+SaltPath, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			select {
			case n := <-size:
				rw.Write(bytes.Repeat([]byte{1}, n))
			case <-time.After(hitsBound):
				http.Error(rw, "the test gave no size", http.StatusGatewayTimeout)
			}
		}))
		for _, n := range []int{0, 31, 33, 64} {
			select {
			case size <- n:
			case <-time.After(hitsBound):
				t.Fatalf("the stand-in route never took the size before the %d-byte answer: a request did not reach it", n)
			}
			if got, err := f.node.HitsSalt(hitsCtx(t), today); err == nil || got != nil {
				t.Errorf("HitsSalt of a %d-byte answer = %x, %v; want an error", n, got, err)
			}
			if len(size) != 0 {
				t.Fatalf("HitsSalt of a %d-byte answer did not reach the stand-in route", n)
			}
		}
	})

	if after := treeSnapshot(t, f.dir); after != before {
		t.Errorf("the follower's folder changed:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	for name, logs := range map[string]*syncBuf{"writer": w.logs, "follower": f.logs} {
		if found := saltLeaks(logs.String(), salt); len(found) != 0 {
			t.Errorf("the %s's log carries the salt (%v):\n%s", name, found, logs)
		}
	}
}

// The salt route's window: UTC yesterday, today and tomorrow at now, spelled
// YYYY-MM-DD, whatever now's own zone, at both ends of a UTC day.
func TestSaltDateNow(t *testing.T) {
	kiritimati := time.FixedZone("UTC+14", 14*3600)
	for _, now := range []time.Time{
		time.Date(2026, 11, 12, 0, 0, 0, 0, time.UTC),
		time.Date(2026, 11, 12, 23, 59, 59, 0, time.UTC),
		time.Date(2026, 11, 13, 13, 0, 0, 0, kiritimati), // 2026-11-12 23:00 UTC
	} {
		for date, want := range map[string]bool{
			"2026-11-11": true, "2026-11-12": true, "2026-11-13": true,
			"2026-11-10": false, "2026-11-14": false,
			"2026-11-12 ": false, "2026-11-1": false, "26-11-12": false, "2026/11/12": false, "": false,
		} {
			if got := saltDateNow(date, now); got != want {
				t.Errorf("saltDateNow(%q, %v) = %v, want %v", date, now, got, want)
			}
		}
	}
	// Months and years turn over.
	if !saltDateNow("2027-01-01", time.Date(2026, 12, 31, 12, 0, 0, 0, time.UTC)) ||
		!saltDateNow("2026-02-28", time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)) {
		t.Error("saltDateNow misses the day across a month or year")
	}
}

// Both routes are the writer's: a follower answers them 409 NOT_WRITER and
// never asks a host, even one it was handed.
func TestHitsRoutesRefusedOnFollower(t *testing.T) {
	w, f := hitsPair(t, &fakeHits{})
	fhost := &fakeHits{salt: bytes.Repeat([]byte{7}, 32)}
	f.node.AttachHits(fhost)
	for _, c := range []struct {
		method, path string
		body         io.Reader
	}{
		{http.MethodPost, HitsPath, strings.NewReader(`{"boot":"b1","seq":1}`)},
		{http.MethodGet, SaltPath + "?date=" + saltToday(), nil},
	} {
		t.Run(c.method+" "+c.path, func(t *testing.T) {
			req, _ := http.NewRequestWithContext(hitsCtx(t), c.method, NodeURL(f.node.Self().NodeID, c.path), c.body)
			resp, err := w.node.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			if code := errCode(t, resp); resp.StatusCode != http.StatusConflict || code != "NOT_WRITER" {
				t.Errorf("a follower answered %d %s, want 409 NOT_WRITER", resp.StatusCode, code)
			}
		})
	}
	if c, d := fhost.calls(), fhost.asked(); len(c) != 0 || len(d) != 0 {
		t.Errorf("the follower's host was asked: %d batches, dates %q", len(c), d)
	}
}
