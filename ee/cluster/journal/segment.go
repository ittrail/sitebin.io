//go:build ee

package journal

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
)

const segSuffix = ".jsonl"

// segInfo is what the journal knows of one segment file. last is first-1 for
// a segment with no record.
type segInfo struct {
	path   string
	first  uint64
	last   uint64
	bytes  int64
	newest int64 // unix ms of the newest record (the file's mtime when reloaded)
}

func segName(epoch, first uint64) string {
	return fmt.Sprintf("%020d-%020d%s", epoch, first, segSuffix)
}

// parseSegName reads <epoch %020d>-<first %020d>.jsonl.
func parseSegName(name string) (epoch, first uint64, ok bool) {
	if len(name) != 20+1+20+len(segSuffix) || !strings.HasSuffix(name, segSuffix) || name[20] != '-' {
		return 0, 0, false
	}
	e, err1 := strconv.ParseUint(name[:20], 10, 64)
	f, err2 := strconv.ParseUint(name[21:41], 10, 64)
	if err1 != nil || err2 != nil {
		return 0, 0, false
	}
	return e, f, true
}

// createSegment makes a new empty segment file, 0600, failing if it exists.
func createSegment(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, err
	}
	if err := f.Chmod(0o600); err != nil && runtime.GOOS != "windows" {
		f.Close()
		os.Remove(path)
		return nil, err
	}
	return f, nil
}

// minRecordBytes is a safe underestimate of the shortest line a record can
// make (`{"s":1,"u":"a","t":0}` and a newline is 22). A file of n bytes holds
// at most n/minRecordBytes records.
const minRecordBytes = 16

// seqPast is the first seq that is strictly past anything a segment named
// first could hold in size bytes.
func seqPast(first uint64, size int64) uint64 {
	return first + uint64(size)/minRecordBytes + 1
}

// tailScan is what scanTail found in the newest segment.
type tailScan struct {
	tail    []Record // the last (up to memMax) good records
	n       int      // how many good records there are
	lastSeq uint64   // the last good seq (first-1 for none)
	good    int64    // bytes of the good prefix
	size    int64    // the file's size
	needNL  bool     // the last good line has no newline
	bad     bool     // there is something after the good prefix
	middle  bool     // ...and a later line parses as a record: not a torn tail
}

// parseRecord is the one definition of a valid record line; Mark refuses
// whatever it would reject.
func parseRecord(line []byte) (Record, bool) {
	var rec Record
	if json.Unmarshal(line, &rec) != nil || rec.Unit == "" || rec.Seq == 0 {
		return rec, false
	}
	return rec, true
}

// createSegmentReplacing is createSegment for a name that is past everything
// published: a file already there is the unpublished leftover of a failed
// attempt (or a crash), so it is removed and the creation retried, rather
// than failing on O_EXCL for ever.
func createSegmentReplacing(path string) (*os.File, error) {
	f, err := createSegment(path)
	if err == nil || !errors.Is(err, os.ErrExist) {
		return f, err
	}
	if rerr := os.Remove(path); rerr != nil {
		return nil, rerr
	}
	return createSegment(path)
}

// scanTail reads a segment from its start, expecting records first, first+1,
// and so on, keeping only the last memMax good records in memory. The good
// prefix ends at the first line that is torn, unparseable or out of order. A
// genuinely torn tail is a bad line with nothing after it that parses as a
// record; when a later line does parse, the defect is in the middle (middle
// is true). Either way the caller cuts nothing: the next records start in a
// new segment past anything these bytes could hold. A read error is returned
// and nothing is concluded from it.
func scanTail(path string, first uint64) (s tailScan, err error) {
	f, err := os.Open(path)
	if err != nil {
		return s, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return s, err
	}
	s.size = st.Size()
	s.lastSeq = first - 1
	r := bufio.NewReaderSize(f, 1<<20)
	want := first
	for {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			rec, ok := parseRecord(line)
			switch {
			case s.bad:
				if ok {
					s.middle = true
					return s, nil
				}
			case ok && rec.Seq == want:
				s.tail = append(s.tail, rec)
				if len(s.tail) > 2*memMax {
					s.tail = append([]Record(nil), s.tail[len(s.tail)-memMax:]...)
				}
				s.n++
				s.lastSeq = rec.Seq
				s.good += int64(len(line))
				want++
				s.needNL = line[len(line)-1] != '\n'
			default:
				s.bad = true
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				if len(s.tail) > memMax {
					s.tail = append([]Record(nil), s.tail[len(s.tail)-memMax:]...)
				}
				return s, nil
			}
			return s, rerr
		}
	}
}

// truncateSync cuts a file to n bytes and fsyncs it.
func truncateSync(path string, n int64) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	err = f.Truncate(n)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// appendNewline ends an unterminated but valid last line.
func appendNewline(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write([]byte{'\n'})
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// readFrom returns the records after seq `after` (up to max, none beyond
// head) from the segments, which are in order. Anything that is not exactly
// the next record - an unreadable or corrupt segment, a gap, a vanished
// file - is ErrReconcile.
func readFrom(segs []segInfo, after uint64, head uint64, max int) ([]Record, error) {
	start := -1
	for i := range segs {
		if segs[i].first <= after+1 {
			start = i
		}
	}
	if start < 0 {
		return nil, ErrReconcile
	}
	out := make([]Record, 0, min(max, 1024))
	want := after + 1
	for i := start; i < len(segs) && len(out) < max && want <= head; i++ {
		if segs[i].first > want {
			return nil, ErrReconcile // a gap between segments
		}
		recs, err := readSegment(segs[i].path, want, head, max-len(out))
		out = append(out, recs...)
		want += uint64(len(recs))
		if err != nil {
			return nil, err
		}
	}
	if len(out) == 0 && want <= head {
		return nil, ErrReconcile
	}
	return out, nil
}

// readSegment reads the records with seq >= want, in order, from one segment,
// up to max and head. A segment that ends early or breaks order is not an
// error here; readFrom's continuity check reports it when the next segment
// does not start where this one stopped.
func readSegment(path string, want, head uint64, max int) ([]Record, error) {
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, ErrReconcile
		}
		return nil, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	var out []Record
	for len(out) < max {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			rec, ok := parseRecord(line) // the same rule Open applies
			if !ok {
				if len(out) == 0 {
					return nil, ErrReconcile // garbage where records are needed
				}
				return out, nil
			}
			if rec.Seq > head {
				return out, nil
			}
			if rec.Seq >= want {
				if len(out) == 0 && rec.Seq != want {
					return nil, ErrReconcile
				}
				if len(out) > 0 && rec.Seq != out[len(out)-1].Seq+1 {
					return out, nil
				}
				out = append(out, rec)
			}
		}
		if rerr != nil {
			if rerr == io.EOF {
				return out, nil
			}
			return nil, rerr
		}
	}
	return out, nil
}

// syncDir fsyncs a directory so a new or removed file survives a crash. It is
// a no-op where the platform cannot do it (Windows).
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
