//go:build ee && !windows

package cluster

import "os"

// replaceFile renames tmp over dst; POSIX replaces an open file atomically.
// See replace_windows.go for why Windows needs more.
func replaceFile(tmp, dst string) error {
	return os.Rename(tmp, dst)
}

// readFile reads path; a POSIX rename never fails a read (see
// replace_windows.go).
func readFile(path string) ([]byte, error) { return os.ReadFile(path) }

// retryTransient runs fn; POSIX removals need no retry (see replace_windows.go).
func retryTransient(fn func() error) error { return fn() }
