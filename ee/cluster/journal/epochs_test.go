//go:build ee

package journal

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
)

// writeSeg writes a segment of epoch starting at first holding the records
// for seqs, one line each, and then tail as it is.
func writeSeg(t *testing.T, dir string, epoch, first uint64, units map[uint64]string, seqs []uint64, tail string) {
	t.Helper()
	var b []byte
	for _, s := range seqs {
		b = append(b, []byte(`{"s":`+itoa(s)+`,"u":"`+units[s]+`","t":`+itoa(1000+s)+"}\n")...)
	}
	b = append(b, tail...)
	if err := os.WriteFile(filepath.Join(dir, segName(epoch, first)), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func itoa(v uint64) string { return strconv.FormatUint(v, 10) }

// Two epochs' segments: Epochs lists both, ReadEpoch answers one epoch's
// records in order across its segments (a torn tail ends its segment, the
// next one goes on, and a segment that is not the last says where it was
// torn), and RemoveEpoch removes only that epoch's segments.
func TestEpochsReadAndRemove(t *testing.T) {
	dir := t.TempDir()
	names := map[uint64]string{}
	for s := uint64(1); s <= 20; s++ {
		names[s] = "site/a" + itoa(s)
	}
	writeSeg(t, dir, 3, 1, names, []uint64{1, 2, 3}, `{"s":4,"u":"site/x`) // a torn tail
	writeSeg(t, dir, 3, 7, nil, nil, "not a record\n")                     // torn before any record
	writeSeg(t, dir, 3, 10, names, []uint64{10, 11}, `{"s":12`)            // the last one's: a crash's
	writeSeg(t, dir, 5, 1, names, []uint64{1, 2}, "")
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	got, err := Epochs(dir)
	if err != nil || !slices.Equal(got, []uint64{3, 5}) {
		t.Fatalf("Epochs = %v, %v, want [3 5]", got, err)
	}
	recs, torn, err := ReadEpoch(dir, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(torn, []uint64{3, 6}) {
		t.Fatalf("ReadEpoch(3) torn %v, want [3 6]", torn)
	}
	var seqs []uint64
	for _, r := range recs {
		seqs = append(seqs, r.Seq)
		if r.Unit != names[r.Seq] {
			t.Errorf("record %d names %q, want %q", r.Seq, r.Unit, names[r.Seq])
		}
	}
	if !slices.Equal(seqs, []uint64{1, 2, 3, 10, 11}) {
		t.Fatalf("ReadEpoch(3) seqs %v, want [1 2 3 10 11]", seqs)
	}
	if recs, torn, err := ReadEpoch(dir, 4); err != nil || len(recs) != 0 || len(torn) != 0 {
		t.Fatalf("ReadEpoch(4) = %v, %v, %v, want nothing", recs, torn, err)
	}

	if err := RemoveEpoch(dir, 3); err != nil {
		t.Fatal(err)
	}
	if got, err := Epochs(dir); err != nil || !slices.Equal(got, []uint64{5}) {
		t.Fatalf("Epochs after RemoveEpoch(3) = %v, %v, want [5]", got, err)
	}
	if recs, torn, err := ReadEpoch(dir, 5); err != nil || len(recs) != 2 || len(torn) != 0 {
		t.Fatalf("ReadEpoch(5) = %v, %v, %v", recs, torn, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "notes.txt")); err != nil {
		t.Fatalf("RemoveEpoch touched a file that is no segment: %v", err)
	}
	// A folder that is not there holds no epoch.
	if got, err := Epochs(filepath.Join(dir, "missing")); err != nil || len(got) != 0 {
		t.Fatalf("Epochs of a missing folder = %v, %v", got, err)
	}
}
