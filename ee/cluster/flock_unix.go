//go:build ee && unix

package cluster

import "syscall"

// lockFile takes an exclusive advisory lock on path, creating it (and its
// directory, 0700) when missing, and blocks until it holds it. Each call opens
// its own descriptor, so it excludes other goroutines and processes alike.
func lockFile(path string) (func(), error) {
	f, err := openLockFile(path)
	if err != nil {
		return nil, err
	}
	for {
		err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX)
		if err != syscall.EINTR {
			break
		}
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
