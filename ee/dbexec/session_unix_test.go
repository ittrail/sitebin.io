//go:build ee && unix

package dbexec

import (
	"os/exec"
	"syscall"
)

// ownSession starts cmd as the Engine starts a command in a container: at the
// head of a session, and so of a process group, of its own.
func ownSession(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }
