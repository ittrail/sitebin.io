//go:build !unix

package gitrepo

import "os/exec"

// detach does nothing here: on Windows the relay is outside the fake git's
// process tree once the starter between them has exited, and taskkill /T
// follows the tree.
func detach(*exec.Cmd) {}
