//go:build ee

package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A switchover's record counts as left on this node only when no switch of
// this process is behind it. A switch writes its record durably before its
// status names it, so a view read between the two must not take the
// record of the switch that just started for one a crash left behind.
func TestHandoverLeftOnlyWithoutASwitchOfThisProcess(t *testing.T) {
	broken := errors.New("the folder cannot be read")
	for _, c := range []struct {
		name    string
		claimed bool
		read    func(n *Node) (bool, error)
		want    bool
		wantErr error
	}{
		{name: "a record and no switch", read: func(*Node) (bool, error) { return true, nil }, want: true},
		{name: "no record", read: func(*Node) (bool, error) { return false, nil }},
		{name: "the record cannot be checked", read: func(*Node) (bool, error) { return false, broken }, wantErr: broken},
		{name: "a switch of this process runs", claimed: true, read: func(*Node) (bool, error) { return true, nil }},
		{name: "a switch claims while the record is read", read: func(n *Node) (bool, error) {
			n.sw.mu.Lock()
			n.sw.claimed = true
			n.sw.claims++
			n.sw.mu.Unlock()
			return true, nil
		}},
		{name: "a switch claims and aborts while the record is read", read: func(n *Node) (bool, error) {
			n.sw.mu.Lock()
			n.sw.claims++
			n.sw.mu.Unlock()
			return true, nil
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			n := &Node{}
			n.sw.claimed = c.claimed
			got, err := n.handoverLeft(func() (bool, error) { return c.read(n) })
			if got != c.want || !errors.Is(err, c.wantErr) {
				t.Errorf("left = %v, %v; want %v, %v", got, err, c.want, c.wantErr)
			}
		})
	}
}

// switchClaims is how many switches n claimed in this process.
func switchClaims(n *Node) uint64 {
	n.sw.mu.Lock()
	defer n.sw.mu.Unlock()
	return n.sw.claims
}

// HandoverLeftAt reads the record in the data folder it is given.
func TestHandoverLeftAtReadsTheFolder(t *testing.T) {
	dir := t.TempDir()
	n := &Node{}
	if left, err := n.HandoverLeftAt(dir); left || err != nil {
		t.Fatalf("an empty folder: left = %v, %v", left, err)
	}
	rec := filepath.Join(dir, filepath.FromSlash(HandoverFile))
	if err := os.MkdirAll(filepath.Dir(rec), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rec, []byte(`{"id":"left"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if left, err := n.HandoverLeftAt(dir); !left || err != nil {
		t.Errorf("a record and no switch: left = %v, %v", left, err)
	}
	n.sw.claimed = true
	if left, err := n.HandoverLeftAt(dir); left || err != nil {
		t.Errorf("a record of this process's switch: left = %v, %v", left, err)
	}
}
