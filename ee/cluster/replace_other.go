//go:build ee && !windows

package cluster

import "os"

// replaceFile renames tmp over dst; POSIX replaces an open file atomically.
// See replace_windows.go for why Windows needs more.
func replaceFile(tmp, dst string) error {
	return os.Rename(tmp, dst)
}

// retryTransient runs fn; POSIX removals need no retry (see replace_windows.go).
func retryTransient(fn func() error) error { return fn() }
