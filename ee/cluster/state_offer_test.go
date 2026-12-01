//go:build ee

package cluster

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestStateLists(t *testing.T) {
	st := goodState()
	if !st.Lists(idF, fpF) || st.Lists(idF, fpX) || st.Lists(idX, fpF) {
		t.Fatal("Lists must need the id and its fingerprint")
	}
}

func leftMarkerExists(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(LeftFile)))
	return err == nil
}

// A state that no longer lists the node (by id OR fingerprint) is a removal:
// the marker is written first, in the same lock hold, and a marker that
// cannot be written adopts nothing.
func TestOfferDecidesRemovalInsideTheLock(t *testing.T) {
	drop := func(s *State) { s.Nodes = s.Nodes[:1] }
	otherFP := func(s *State) { s.Nodes[1].Fingerprint = fpX }
	for name, mod := range map[string]func(*State){"id gone": drop, "fingerprint changed": otherFP} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			seed(t, dir, goodState())
			s := newStore(dir)
			s.self = &selfRef{id: idF, fingerprint: fpF}
			before := readBytes(t, dir)
			s.writeLeft = func(path string, data []byte) error {
				if string(readBytes(t, dir)) != string(before) {
					t.Error("the state was written before the left marker")
				}
				return writeDurable(path, data)
			}
			remote := goodState()
			remote.Revision = 6
			mod(&remote)
			adopted, removed, err := s.offer(remote, idW)
			if err != nil || !adopted || !removed || !leftMarkerExists(dir) {
				t.Fatalf("adopted=%v removed=%v err=%v marker=%v", adopted, removed, err, leftMarkerExists(dir))
			}
		})
	}

	t.Run("marker write fails", func(t *testing.T) {
		dir := t.TempDir()
		seed(t, dir, goodState())
		s := newStore(dir)
		s.self = &selfRef{id: idF, fingerprint: fpF}
		s.writeLeft = func(string, []byte) error { return errors.New("disk full") }
		before := readBytes(t, dir)
		remote := goodState()
		remote.Revision = 6
		drop(&remote)
		adopted, removed, err := s.offer(remote, idW)
		if err == nil || adopted || removed {
			t.Fatalf("adopted=%v removed=%v err=%v", adopted, removed, err)
		}
		if string(readBytes(t, dir)) != string(before) || leftMarkerExists(dir) {
			t.Fatal("a failed marker write changed the state or left a marker")
		}
		// The next round retries and succeeds.
		s.writeLeft = nil
		if adopted, removed, err := s.offer(remote, idW); err != nil || !adopted || !removed {
			t.Fatalf("retry: %v %v %v", adopted, removed, err)
		}
	})

	t.Run("still listed", func(t *testing.T) {
		dir := t.TempDir()
		seed(t, dir, goodState())
		s := newStore(dir)
		s.self = &selfRef{id: idF, fingerprint: fpF}
		remote := goodState()
		remote.Revision = 6
		if adopted, removed, err := s.offer(remote, idW); err != nil || !adopted || removed || leftMarkerExists(dir) {
			t.Fatalf("%v %v %v", adopted, removed, err)
		}
	})
}
