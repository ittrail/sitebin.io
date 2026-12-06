//go:build ee && !unix

package repl

// GiveNodeOwner has no owner to give where there are no uids.
func GiveNodeOwner(dataDir, path string) error { return nil }
