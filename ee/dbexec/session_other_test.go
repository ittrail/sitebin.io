//go:build ee && !unix

package dbexec

import "os/exec"

func ownSession(*exec.Cmd) {}
