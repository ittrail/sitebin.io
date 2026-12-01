//go:build ee && unix

package repl

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/delta"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/store"
)

func jsonBody(t *testing.T, v any) io.Reader {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(b)
}

// unblockFIFO lets a reader stuck opening the FIFO at p go on: opening it
// for writing completes the reader's open. It does nothing to anything else.
func unblockFIFO(p string) {
	if fi, err := os.Lstat(p); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
		return
	}
	if fd, err := syscall.Open(p, syscall.O_WRONLY|syscall.O_NONBLOCK, 0); err == nil {
		syscall.Close(fd)
	}
}

// A FIFO where a file or a parent folder is expected is refused at once and
// never holds a stream slot: opening one without O_NONBLOCK blocks in the
// kernel, where nothing can interrupt it.
func TestFIFOsNeverHoldASlot(t *testing.T) {
	rg := newRig(t, rigOpts{maxStreams: 1})
	plain := rg.root.Sites["plain"].ViewID
	viewer := rg.root.Sites["viewer"].ViewID
	files := filepath.Join(rg.dir, "sites", plain, "files")
	meta := filepath.Join(rg.dir, "sites", viewer, "meta.json")
	if err := os.Remove(meta); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{filepath.Join(files, "pipe"), filepath.Join(files, "pdir"), meta} {
		if err := syscall.Mkfifo(p, 0o644); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { unblockFIFO(p) }) // before the server's Close, which waits for handlers
	}
	client := &http.Client{Timeout: 3 * time.Second}
	sig, _ := delta.Signature{Block: delta.MinBlock}.MarshalBinary()
	for _, rel := range []string{"sites/" + plain + "/files/pipe", "sites/" + plain + "/files/pdir/index.html"} {
		for _, route := range []string{"file", "delta"} {
			start := time.Now()
			var resp *http.Response
			var err error
			if route == "file" {
				resp, err = client.Get(rg.url(FilePath, fileURL(store.SiteUnit(plain), rel)))
			} else {
				resp, err = client.Post(rg.url(DeltaPath, nil), "application/json", jsonBody(t, DeltaRequest{Unit: store.SiteUnit(plain), Path: store.RawPath(rel), Signature: sig}))
			}
			if err != nil {
				t.Fatalf("%s %s: %v (the FIFO held the stream)", route, rel, err)
			}
			var pe *wire.PeerError
			errors.As(wire.DecodePeerError(resp), &pe)
			if resp.StatusCode != 404 || pe.Code != CodeGone {
				t.Errorf("%s %s = %d %+v", route, rel, resp.StatusCode, pe)
			}
			if el := time.Since(start); el > time.Second {
				t.Errorf("%s %s took %v", route, rel, el)
			}
		}
	}
	// A meta.json that is a FIFO is no "gone" site, and answers at once.
	start := time.Now()
	resp, err := client.Get(rg.url(SitePath, q("id", viewer)))
	if err != nil {
		t.Fatalf("site with a FIFO meta.json: %v", err)
	}
	var pe *wire.PeerError
	errors.As(wire.DecodePeerError(resp), &pe)
	if resp.StatusCode != 500 || pe.Code != CodeWalkFailed || time.Since(start) > time.Second {
		t.Errorf("site with a FIFO meta.json = %d %+v after %v", resp.StatusCode, pe, time.Since(start))
	}
	// The one slot is free: a real file streams.
	resp, err = client.Get(rg.url(FilePath, fileURL(store.SiteUnit(plain), "sites/"+plain+"/files/index.html")))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || resp.Trailer.Get(TrailerSHA) == "" {
		t.Fatalf("after the FIFOs = %d", resp.StatusCode)
	}
}

// A site folder whose state cannot be read is an error, never "not there".
// Runs as a non-root unix user.
func TestUnreadableSitesIsNoGoneSite(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("needs a non-root unix user")
	}
	rg := newRig(t, rigOpts{})
	plain := rg.root.Sites["plain"].ViewID
	sites := filepath.Join(rg.dir, "sites")
	if err := os.Chmod(sites, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(sites, 0o755) })
	var s SiteAnswer
	if st, code := rg.getJSON(t, SitePath, q("id", plain), &s); st != 500 || code != CodeWalkFailed {
		t.Fatalf("site under an unreadable sites/ = %d %s (exists %v)", st, code, s.Exists)
	}
	var m ManifestAnswer
	for _, u := range []string{store.SiteUnit(plain), store.SiteStatsUnit(plain)} {
		if st, code := rg.getJSON(t, ManifestPath, q("unit", u), &m); st != 500 || code != CodeWalkFailed {
			t.Errorf("manifest %s under an unreadable sites/ = %d %s", u, st, code)
		}
	}
}
