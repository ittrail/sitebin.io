//go:build ee && !unix && !windows

package cluster

import "errors"

// lockFile is not available on this platform; cluster mode needs a file lock.
func lockFile(path string) (func(), error) {
	return nil, errors.New("cluster: file locking is not supported on this platform")
}
