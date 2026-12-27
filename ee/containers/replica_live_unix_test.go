//go:build ee && !windows

package containers

import (
	"fmt"
	"os"
	"syscall"
)

// lvOwner is a file's user and group, as docker run takes them.
func lvOwner(fi os.FileInfo) string {
	st := fi.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
}
