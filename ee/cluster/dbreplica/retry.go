//go:build ee

package dbreplica

import "path"

// retryName lies beside the site's switch, in <Dir>/<site>.
const retryName = ".retry"

// SetRetry notes that the operator wants the replicas of one site tried again
// now: without the wait after a failure, also the ones that were given up. It
// asks for no new copy. The replica manager removes the note (ClearRetry) once
// it has acted on it.
func SetRetry(dataDir, site string) error {
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	_, err = writeDurable(root, path.Join(Dir, site, retryName), nil)
	return err
}

// RetryAsked reports whether that note is there.
func RetryAsked(dataDir, site string) (bool, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return false, err
	}
	defer root.Close()
	rel := path.Join(Dir, site, retryName)
	return present(root, rel, func() error {
		_, err := root.Lstat(rel)
		return err
	})
}

// ClearRetry removes the note.
func ClearRetry(dataDir, site string) error {
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	return remove(root, path.Join(Dir, site, retryName))
}
