//go:build ee

package cluster

import (
	"errors"
	"fmt"
	"time"
)

// The node's CLI lock (CLILockFile): every writing CLI command holds it
// shared for as long as it runs, and a switchover holds it exclusively, so a
// switchover never begins while a command writes, and no command begins
// while a switchover runs. Both holds are flocks (LockFileEx on Windows): the
// kernel drops them with the process, so a killed command never leaves the
// node locked.

// ErrCLILocked is a shared hold refused because a switchover holds the CLI
// lock exclusively.
var ErrCLILocked = errors.New("a switchover holds this node's CLI lock")

// cliLockPoll is how often holdCLIExclusive tries again.
const cliLockPoll = 100 * time.Millisecond

// cliLockTried, when set, runs after each try of holdCLIExclusive that
// found the lock held: the event a test waits for.
var cliLockTried func()

// holdCLIShared takes the CLI lock shared, beside any other command's, and
// never waits: ErrCLILocked while a switchover holds it.
func holdCLIShared(dataDir string) (release func(), err error) {
	release, ok, err := tryLockFile(abs(dataDir, CLILockFile), true)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrCLILocked
	}
	return release, nil
}

// holdCLIExclusive takes the CLI lock exclusively, trying every 100 ms for
// at most wait (0: once), while commands still hold it shared.
func holdCLIExclusive(dataDir string, wait time.Duration) (release func(), err error) {
	deadline := time.Now().Add(wait)
	for {
		release, ok, err := tryLockFile(abs(dataDir, CLILockFile), false)
		if err != nil {
			return nil, err
		}
		if ok {
			return release, nil
		}
		if cliLockTried != nil {
			cliLockTried()
		}
		left := time.Until(deadline)
		if left <= 0 {
			return nil, fmt.Errorf("a CLI command still holds this node's CLI lock after %v", wait)
		}
		time.Sleep(min(cliLockPoll, left))
	}
}
