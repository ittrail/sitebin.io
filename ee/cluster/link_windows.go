//go:build ee && windows

package cluster

import (
	"errors"
	"os"
)

// makeLinkAt makes dst, a slash path below r, a link to target, as the
// live link src is: a set-aside keeps a link as a link, never what it
// points at. Windows is a development and test platform only, where a
// symlink needs elevation. Without it the copy is a regular file holding
// the link's target: a directory junction would be the other way, but an
// instance restore copies the cluster folder (carryCluster) and takes only
// files, folders and symlinks, so a junction in a set-aside would stop it.
func makeLinkAt(r *os.Root, _, _, target, dst string) error {
	if err := r.Symlink(target, dst); err == nil {
		return nil
	}
	f, err := r.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.WriteString(target)
	serr := f.Sync()
	return errors.Join(werr, serr, f.Close())
}
