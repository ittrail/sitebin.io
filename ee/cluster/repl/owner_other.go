//go:build ee && !unix

package repl

// GiveNodeOwner has no owner to give where there are no uids.
func GiveNodeOwner(dataDir, path string) error { return nil }

// CheckNodeFolder has no owner to check where there are no uids.
func CheckNodeFolder(dataDir, dir string) error { return nil }
