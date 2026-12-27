//go:build ee && unix

package dbreplica

import (
	"os"
	"syscall"
	"testing"
)

// The servers on it run as Sitebin's own user, and nobody changes the owner of
// anything.
func TestACopysFolderIsSitebinsOwn(t *testing.T) {
	dir := newNode(t)
	data, err := MakeCopy(dir, siteA, "db")
	if err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(at(dir, siteA, "db", data))
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	if int(st.Uid) != os.Getuid() || int(st.Gid) != os.Getgid() || fi.Mode().Perm() != 0o700 {
		t.Errorf("it is %v of %d:%d", fi.Mode(), st.Uid, st.Gid)
	}
}
