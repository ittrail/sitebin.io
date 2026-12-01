//go:build ee

package cluster

import (
	"os"
	"path/filepath"
)

// openLockFile opens (creating) the lock file, making its directory 0700.
func openLockFile(path string) (*os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
}

// withNodeLock runs fn holding the node lock (cluster/lock). The lock must
// never be nested: a second descriptor in the same call chain blocks on
// itself. Separate goroutines and processes simply queue.
func withNodeLock(dataDir string, fn func() error) error {
	unlock, err := lockFile(filepath.Join(dataDir, filepath.FromSlash(LockFile)))
	if err != nil {
		return err
	}
	defer unlock()
	return fn()
}

// writeDurable replaces path with data: a temp file in the same directory is
// written, fsynced, chmodded 0600 and renamed into place, then the directory
// is fsynced. Missing parent directories are created 0700.
func writeDurable(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	ok := false
	defer func() {
		if !ok {
			os.Remove(name)
		}
	}()
	_, err = tmp.Write(data)
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Chmod(name, 0o600); err != nil {
		return err
	}
	if err := replaceFile(name, path); err != nil {
		return err
	}
	ok = true
	return syncDir(dir)
}
