//go:build unix && !linux

package main

import (
	"os"
	"syscall"
)

// dataIn: see backupdata_linux.go. Here it is what the file has allocated.
func dataIn(f *os.File, size int64) int64 {
	fi, err := f.Stat()
	if err != nil {
		return size
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return size
	}
	return min(size, int64(st.Blocks)*512)
}
