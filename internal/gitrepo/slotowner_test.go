package gitrepo

import (
	"context"
	"errors"
	"testing"
	"time"
)

// One owner's requests hold every git process but one while nobody else waits,
// so there is always one for whoever comes next.
func TestSlotOwner(t *testing.T) {
	NeedGit(t)
	for max, share := range map[int]int{1: 1, 2: 1, 3: 2, 4: 3, 8: 7} {
		r, _ := newRunner(t, max)
		one := WithSlotWait(WithSlotOwner(context.Background(), "one"), 50*time.Millisecond)
		var held []func()
		for range share {
			release, err := r.acquire(one)
			if err != nil {
				t.Fatalf("%d processes: %v", max, err)
			}
			held = append(held, release)
		}
		if _, err := r.acquire(one); !errors.Is(err, ErrBusy) {
			t.Errorf("%d processes: owner one holds more than %d: %v", max, share, err)
		}
		if share < max {
			release, err := r.acquire(WithSlotOwner(context.Background(), "two"))
			if err != nil {
				t.Errorf("%d processes: owner two beside owner one: %v", max, err)
			} else {
				release()
			}
		}
		// What waits for a share gets it when it is given back.
		waited := make(chan error, 1)
		go func() {
			release, err := r.acquire(WithSlotOwner(context.Background(), "one"))
			if err == nil {
				release()
			}
			waited <- err
		}()
		r.waiting(t, 1)
		for _, release := range held {
			release()
		}
		if err := <-waited; err != nil {
			t.Errorf("%d processes: a share given back: %v", max, err)
		}
		if len(r.held) != 0 || r.running != 0 || len(r.queue) != 0 {
			t.Errorf("%d processes: %v held, %d running and %d waiting are left", max, r.held, r.running, len(r.queue))
		}
	}
}

// While others wait, one owner gets no process beyond half of them, however
// long its own requests have waited already. Below that its turn counts.
func TestSlotOwnerMakesWayForOthers(t *testing.T) {
	NeedGit(t)
	r, _ := newRunner(t, 4)
	ctx := func(owner string) context.Context {
		return WithSlotWait(WithSlotOwner(context.Background(), owner), 10*time.Second)
	}
	take := func(owner string) func() {
		t.Helper()
		release, err := r.acquire(ctx(owner))
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	ones := []func(){take("one"), take("one"), take("one")}
	two := take("two")

	got := make(chan string)
	next := make(chan struct{})
	wait := func(owner string) {
		n := len(r.queued())
		go func() {
			release, err := r.acquire(ctx(owner))
			if err != nil {
				got <- owner + ": " + err.Error()
				return
			}
			got <- owner
			<-next
			release()
		}()
		r.waiting(t, n+1)
	}
	wait("one")
	wait("two")
	wait("three")
	for i, want := range []string{"two", "one", "three"} {
		if i < 2 {
			ones[i]()
		} else {
			two()
		}
		if g := <-got; g != want {
			t.Fatalf("process %d given back went to %s, want %s", i+1, g, want)
		}
	}
	close(next)
	ones[2]()
}

// Whoever gives up no longer holds the others back.
func TestSlotWaiterThatGivesUp(t *testing.T) {
	NeedGit(t)
	r, _ := newRunner(t, 4)
	one := WithSlotOwner(context.Background(), "one")
	var held []func()
	for range 2 {
		release, err := r.acquire(one)
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, release)
	}
	for _, owner := range []string{"two", "three"} {
		release, err := r.acquire(WithSlotOwner(context.Background(), owner))
		if err != nil {
			t.Fatal(err)
		}
		held = append(held, release)
	}
	gone, cancel := context.WithCancel(WithSlotOwner(context.Background(), "four"))
	gaveUp := make(chan error, 1)
	go func() {
		_, err := r.acquire(gone)
		gaveUp <- err
	}()
	r.waiting(t, 1)
	cancel()
	if err := <-gaveUp; !errors.Is(err, ErrBusy) {
		t.Fatalf("a wait that was cut off: %v", err)
	}
	held[2]()
	release, err := r.acquire(WithSlotWait(one, 50*time.Millisecond))
	if err != nil {
		t.Fatalf("a third process with nobody waiting: %v", err)
	}
	release()
	held[0]()
	held[1]()
	held[3]()
	if len(r.held) != 0 || r.running != 0 {
		t.Errorf("%v held and %d running are left", r.held, r.running)
	}
}

func (r *Runner) queued() []*slotWaiter {
	r.slotMu.Lock()
	defer r.slotMu.Unlock()
	return r.queue
}

// waiting waits until n requests wait for a process.
func (r *Runner) waiting(t *testing.T, n int) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); len(r.queued()) != n; time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d requests wait, want %d", len(r.queued()), n)
		}
	}
}
