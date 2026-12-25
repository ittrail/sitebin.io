//go:build !linux

package fsx

import "os"

// Into is rename: only Linux has folders of a project of their own (see
// project_linux.go).
func Into(_ *os.Root, _ string, _ *os.Root, _ string, rename func() error) error { return rename() }

// Out has nothing to do here.
func Out(*os.Root, string) error { return nil }

// Room knows no limits here.
func Room(string, string) (bytes, entries int64, limited bool) { return 0, 0, false }
