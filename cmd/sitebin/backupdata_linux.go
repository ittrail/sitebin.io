package main

import (
	"io"
	"os"

	"golang.org/x/sys/unix"
)

// dataIn is how many of the first size bytes of f are data, asked of the file
// system hole by hole. All of them where it knows no holes. f is at its start
// again afterwards.
func dataIn(f *os.File, size int64) (data int64) {
	fd := int(f.Fd())
	defer unix.Seek(fd, 0, io.SeekStart)
	for at := int64(0); at < size; {
		start, err := unix.Seek(fd, at, unix.SEEK_DATA)
		if err == unix.ENXIO {
			return data // a hole up to the end
		}
		if err != nil {
			return size
		}
		end, err := unix.Seek(fd, start, unix.SEEK_HOLE)
		if err != nil {
			return size
		}
		data += max(0, min(end, size)-min(start, size))
		at = max(end, at+1) // whoever writes to it meanwhile
	}
	return data
}
