//go:build ee && !windows

package cluster

import "os"

// makeLinkAt makes dst, a slash path below r, a link to target, as the
// live link src is: a set-aside keeps a link as a link, never what it
// points at.
func makeLinkAt(r *os.Root, _, _, target, dst string) error {
	return r.Symlink(target, dst)
}
