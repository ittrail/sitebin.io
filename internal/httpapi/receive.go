package httpapi

import (
	"bytes"
	"io"
	"math"
	"os"
	"path/filepath"
	"sync"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A client sends a body as slowly as it likes. Whatever others wait for — a
// site's lock, one of the instance's few places to unpack an archive or to
// run git — is therefore taken only once the body has arrived: receive takes
// it in, to memory or a file under <data>/tmp, and what follows reads that.

const (
	// receiveInMemory is the largest body kept in memory.
	receiveInMemory = 256 << 10
	// receiveCheckEvery is how many bytes one body may bring between two
	// looks at the free space; receiveMinFree is what the volume keeps.
	receiveCheckEvery = 16 << 20
	receiveMinFree    = 256 << 20
)

var (
	errReceiveBusy = &apiError{429, "this site is already receiving as much as it can hold; send the uploads one after another"}
	errDiskLow     = &apiError{503, "the server is short of disk space; try again later"}
)

// received is a body that has arrived whole. Close it to give its room back.
type received struct {
	io.Reader
	io.ReaderAt
	size int64
	file *receivingFile // nil: in memory
}

func (r *received) Close() error {
	if r.file != nil {
		r.file.end()
	}
	return nil
}

// receive reads r to its end, for site. More than limit bytes are
// store.ErrTooLarge; an error of r's is returned as it is.
func (a *API) receive(site *store.Site, r io.Reader, limit int64) (*received, error) {
	if limit < math.MaxInt64 {
		r = io.LimitReader(r, limit+1)
	}
	var head bytes.Buffer
	n, err := io.CopyN(&head, r, receiveInMemory+1)
	if err != nil && err != io.EOF {
		return nil, err
	}
	if n > limit {
		return nil, store.ErrTooLarge
	}
	if err == io.EOF {
		b := bytes.NewReader(head.Bytes())
		return &received{Reader: b, ReaderAt: b, size: n}, nil
	}
	f, err := a.newReceivingFile(site)
	if err != nil {
		return nil, err
	}
	n, err = io.Copy(f, io.MultiReader(&head, r))
	if err == nil && n > limit {
		err = store.ErrTooLarge
	}
	if err == nil {
		_, err = f.f.Seek(0, io.SeekStart)
	}
	if err != nil {
		f.end()
		return nil, err
	}
	return &received{Reader: f.f, ReaderAt: f.f, size: n, file: f}, nil
}

// receipts is what the sites are receiving right now, in bytes, by view id.
type receipts struct {
	mu    sync.Mutex
	bytes map[string]int64
}

// uploadsInto counts the uploads that put file after file into a site as it
// serves, by view id. The site's lock does not say that one is under way: a file
// takes it only once it has arrived, and those before it are in the site then.
type uploadsInto struct {
	mu sync.Mutex
	n  map[string]int
}

// begin counts one more until end is called.
func (u *uploadsInto) begin(viewID string) (end func()) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.n == nil {
		u.n = make(map[string]int)
	}
	u.n[viewID]++
	return sync.OnceFunc(func() {
		u.mu.Lock()
		defer u.mu.Unlock()
		if u.n[viewID]--; u.n[viewID] == 0 {
			delete(u.n, viewID)
		}
	})
}

func (u *uploadsInto) underWay(viewID string) bool {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.n[viewID] > 0
}

// receivingFile is the temp file a large body goes to. What all of one site's
// hold together is bounded by twice what the site may hold, and none grows
// once the volume is short of space.
type receivingFile struct {
	a         *API
	f         *os.File
	id        string
	most      int64 // for the site
	n         int64
	unchecked int64 // bytes since the free space was looked at
	ended     bool
}

func (a *API) newReceivingFile(site *store.Site) (*receivingFile, error) {
	dir := filepath.Join(a.cfg.DataDir, "tmp")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(dir, "receive-*")
	if err != nil {
		return nil, err
	}
	// Without a name, no crash leaves it behind. Windows keeps an open file's
	// name; there end removes it.
	os.Remove(f.Name())
	rf := &receivingFile{a: a, f: f, id: site.ViewID, most: math.MaxInt64, unchecked: receiveCheckEvery}
	if c := a.st.EffMaxBytes(site); c < math.MaxInt64/4 {
		rf.most = 2*c + uploadFormRoom
	}
	return rf, nil
}

func (f *receivingFile) Write(p []byte) (int, error) {
	if f.unchecked += int64(len(p)); f.unchecked >= receiveCheckEvery {
		f.unchecked = 0
		if free, err := f.a.freeSpace(); err == nil && free < receiveMinFree {
			f.a.log.Warn("an upload was refused: the data volume is short of space", "id", f.id, "free_bytes", free)
			return 0, errDiskLow
		}
	}
	rs := &f.a.receipts
	rs.mu.Lock()
	if rs.bytes == nil {
		rs.bytes = make(map[string]int64)
	}
	if rs.bytes[f.id]+int64(len(p)) > f.most {
		rs.mu.Unlock()
		return 0, errReceiveBusy
	}
	rs.bytes[f.id] += int64(len(p))
	rs.mu.Unlock()
	f.n += int64(len(p))
	return f.f.Write(p)
}

func (f *receivingFile) end() {
	if f.ended {
		return
	}
	f.ended = true
	f.f.Close()
	os.Remove(f.f.Name())
	rs := &f.a.receipts
	rs.mu.Lock()
	defer rs.mu.Unlock()
	if rs.bytes[f.id] -= f.n; rs.bytes[f.id] <= 0 {
		delete(rs.bytes, f.id)
	}
}

// freeSpace is the data volume's; an error where it cannot be asked.
func (a *API) freeSpace() (uint64, error) {
	if a.diskFree != nil {
		return a.diskFree()
	}
	return analytics.DiskFree(a.cfg.DataDir)
}
