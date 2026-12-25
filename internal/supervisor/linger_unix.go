//go:build !windows

package supervisor

import (
	"os"
	"syscall"
)

func signalLinger(p *os.Process) { _ = p.Signal(syscall.SIGUSR2) }
