//go:build ee && windows

package cluster

import "golang.org/x/sys/windows"

// lockFile takes an exclusive lock on path with LockFileEx, creating it (and
// its directory, 0700) when missing, and blocks until it holds it. Each call
// opens its own handle, so it excludes other goroutines and processes alike.
func lockFile(path string) (func(), error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	h := windows.Handle(f.Fd())
	ol := new(windows.Overlapped)
	if err := windows.LockFileEx(h, windows.LOCKFILE_EXCLUSIVE_LOCK, 0, 1, 0, ol); err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = windows.UnlockFileEx(h, 0, 1, 0, ol)
		_ = f.Close()
	}, nil
}
