//go:build ee

package journal

import (
	"bufio"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
)

// The journal of a node that stopped being the writer is read once more,
// at its next start as a follower: what it wrote after another node took
// over is set aside, and then its segments go. Open removes the
// segments of older epochs too, but only on a writer, which never sets
// anything aside.

// Epochs lists the epochs dir holds segments of, in ascending order. A
// folder that is not there holds none; a name that is no segment's is left
// out.
func Epochs(dir string) ([]uint64, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []uint64
	for _, e := range ents {
		ep, _, ok := parseSegName(e.Name())
		if !ok || e.IsDir() || slices.Contains(out, ep) {
			continue
		}
		out = append(out, ep)
	}
	slices.Sort(out)
	return out, nil
}

// epochSegments are the paths of epoch's segments in dir, by their first
// seq.
func epochSegments(dir string, epoch uint64) ([]segInfo, error) {
	ents, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var segs []segInfo
	for _, e := range ents {
		ep, first, ok := parseSegName(e.Name())
		if !ok || e.IsDir() || ep != epoch {
			continue
		}
		segs = append(segs, segInfo{path: filepath.Join(dir, e.Name()), first: first})
	}
	sort.Slice(segs, func(a, b int) bool { return segs[a].first < segs[b].first })
	return segs, nil
}

// ReadEpoch answers every record of epoch's segments in dir, in seq order.
// Each segment is read from its start up to its first line that is not the
// next record (a torn tail ends a segment, and the next segment goes on); a
// record that is not past the one before it is left out. A segment that
// cannot be read is an error: nothing is concluded from it.
//
// torn lists, for every segment but the last that ended in a line that is
// not the next record, the seq of the last record it held (its first seq
// minus one when it held none): a record after it may be lost, which the
// last segment's torn tail, a crash's, does not say.
func ReadEpoch(dir string, epoch uint64) (recs []Record, torn []uint64, err error) {
	segs, err := epochSegments(dir, epoch)
	if err != nil {
		return nil, nil, err
	}
	var out []Record
	for i, s := range segs {
		got, cut, err := readWhole(s.path)
		if err != nil {
			return nil, nil, err
		}
		if cut && i < len(segs)-1 {
			last := max(s.first, 1) - 1
			if len(got) > 0 {
				last = got[len(got)-1].Seq
			}
			torn = append(torn, last)
		}
		for _, r := range got {
			if len(out) > 0 && r.Seq <= out[len(out)-1].Seq {
				continue
			}
			out = append(out, r)
		}
	}
	return out, torn, nil
}

// readWhole reads one segment's records from its start, in order, up to the
// first line that is not a record past the one before it; torn says one
// ended it before the end of the file.
func readWhole(path string) (out []Record, torn bool, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 256<<10)
	for {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			rec, ok := parseRecord(line)
			if !ok || (len(out) > 0 && rec.Seq <= out[len(out)-1].Seq) {
				return out, true, nil
			}
			out = append(out, rec)
		}
		if rerr == io.EOF {
			return out, false, nil
		}
		if rerr != nil {
			return nil, false, rerr
		}
	}
}

// RemoveEpoch removes epoch's segments from dir, the newest first, then
// fsyncs dir. A segment already gone is no error; one that cannot be
// removed is, and the older ones stay: what is left still begins where the
// epoch's records began.
func RemoveEpoch(dir string, epoch uint64) error {
	segs, err := epochSegments(dir, epoch)
	if err != nil || len(segs) == 0 {
		return err
	}
	for i := len(segs) - 1; i >= 0; i-- {
		if err := os.Remove(segs[i].path); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return syncDir(dir)
}
