package fsxtest

import (
	"errors"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Swapped runs fn again and again for a second, each time within the time
// limit, while the entries at a and b are exchanged as fast as they can be
// (RENAME_EXCHANGE: neither name is ever missing), as a container does that
// wants Sitebin to open something else than it has just looked at. The
// exchanging ends with the test.
func Swapped(t *testing.T, what, a, b string, fn func()) {
	t.Helper()
	exchange := func() error {
		return unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
	}
	if err := exchange(); errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		t.Skipf("no RENAME_EXCHANGE on this filesystem: %v", err)
	} else if err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		for {
			select {
			case <-stop:
				return
			default:
				exchange()
			}
		}
	})
	t.Cleanup(func() { close(stop); wg.Wait() })

	runs := 0
	for end := time.Now().Add(time.Second); time.Now().Before(end) && !t.Failed(); runs++ {
		Within(t, what, []string{a, b}, fn)
	}
	t.Logf("%s: %d runs", what, runs)
}
