package fsxtest

import (
	"os"
	"syscall"
	"testing"
)

// AsUser runs the rest of the test as a user permission bits bind, and
// answers asRoot, which runs fn as root: to make what is somebody else's, and
// to remove it before the test ends. It needs a test that root started, and
// skips any other.
func AsUser(t *testing.T) (asRoot func(fn func())) {
	t.Helper()
	const nobody = 65534
	if os.Geteuid() != 0 {
		t.Skip("only root can make what is somebody else's")
	}
	become := func(uid int) {
		if err := syscall.Setresuid(uid, uid, 0); err != nil { // of every thread
			panic(err)
		}
	}
	become(nobody)
	t.Cleanup(func() { become(0) })
	return func(fn func()) {
		become(0)
		defer become(nobody)
		fn()
	}
}
