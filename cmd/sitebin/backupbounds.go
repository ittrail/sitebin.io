package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

// A container writes what it likes into its site's folder. Some of it takes
// next to nothing there and no end of time and room in an archive: a file of a
// terabyte that is one hole, a file with ten thousand names, millions of empty
// ones. So there is a bound to what one site can cost a backup, in bytes, names
// and time (siteBounds). Past it the file, or the rest of the site, is left out
// and named, and the backup of the others goes on.
//
// What a site has on the disk is never too much. The bound is for what an
// archive holds beyond that: siteAir bytes, and siteAirPerByte more for each
// byte that is on the disk, because databases do leave holes in their files.
var (
	siteAir        int64 = 4 << 30
	siteAirPerByte int64 = 3
	siteNames            = 4_000_000
	// A site may take siteTime, a second more for every siteRate bytes of it on
	// the disk, and siteTimePerName more for every name. The time the reader of
	// the archive takes is not the site's: the archive can go over a slow line.
	siteTime              = 30 * time.Minute
	siteRate        int64 = 1 << 20
	siteTimePerName       = 10 * time.Millisecond
	// siteSkips is how many of the entries a site's backup leaves out are named
	// one by one.
	siteSkips = 1000
)

// siteBounds is what the backup of one site has taken so far.
type siteBounds struct {
	start time.Time
	out   *countingWriter // what the archive goes to
	took  time.Duration   // what out had taken at start
	names int
	disk  int64 // bytes of its files that are on the disk
	air   int64 // bytes of the archive beyond those
	// seen are the files counted in disk, each once: neither another name of a
	// file nor one that is moved to where the walk still comes to is on the
	// disk again. Small ones are not kept; siteNames bounds them.
	seen  map[fileID]struct{}
	skips int // entries left out
}

// fileID names a file whatever its path is.
type fileID struct{ dev, ino uint64 }

// smallFile is a size there is no use in looking for holes at.
const smallFile = 4 << 10

func newSiteBounds(out *countingWriter) *siteBounds {
	return &siteBounds{start: time.Now(), out: out, took: out.took, seen: map[fileID]struct{}{}}
}

// time is how long the backup of the site took so far, without the time the
// archive took to be written.
func (b *siteBounds) time() time.Duration { return time.Since(b.start) - (b.out.took - b.took) }

// timeAllowed is how long it may take.
func (b *siteBounds) timeAllowed() time.Duration {
	return siteTime + time.Duration(b.disk/siteRate)*time.Second + time.Duration(b.names)*siteTimePerName
}

// room is how many bytes more the archive may hold that are not on the disk.
func (b *siteBounds) room() int64 { return siteAir + siteAirPerByte*b.disk - b.air }

// errRestTooMuch and errRestTooLong are why the rest of a site is left out.
var (
	errRestTooMuch = errors.New("the names of its files alone take more than a backup holds of a site beside what is on the disk")
	errRestTooLong = errors.New("reading it takes too long for what is on the disk")
)

// name counts the entry rel. An error is why nothing more of the site is to go
// into the archive.
func (b *siteBounds) name(rel string) error {
	if b.air += int64(len(rel)); b.room() < 0 {
		return errRestTooMuch
	}
	if b.names++; b.time() > b.timeAllowed() {
		return errRestTooLong
	}
	return nil
}

// errHollow is why a file is left out: too little of it is on the disk.
type errHollow struct{ size, disk int64 }

func (e errHollow) Error() string {
	return fmt.Sprintf("it would take %s in the archive and has %s on the disk that the archive does not hold yet; a backup takes only so much of a site beside what is on the disk",
		store.HumanBytes(e.size), store.HumanBytes(e.disk))
}

// file counts the open file f, of which the archive is to hold what info says.
// An error is why it is not to.
func (b *siteBounds) file(f *os.File, info fs.FileInfo) error {
	size, disk := info.Size(), info.Size()
	if id, names := identity(info); id != (fileID{}) && (names > 1 || size > smallFile) {
		if _, ok := b.seen[id]; ok {
			disk = 0
		} else {
			b.seen[id] = struct{}{}
			if size > smallFile {
				disk = onDisk(f, info)
			}
		}
	}
	b.disk += disk
	air := size - disk
	if air > b.room() {
		return errHollow{size, disk}
	}
	b.air += air
	return nil
}
