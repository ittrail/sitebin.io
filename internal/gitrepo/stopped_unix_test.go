//go:build unix

package gitrepo

import (
	"os/exec"
	"syscall"
)

// detach puts the fake git's relay in a process group of its own: the stop
// kills the fake git's group, never the relay.
func detach(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }
