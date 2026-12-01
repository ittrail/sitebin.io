//go:build ee

package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

// promotedMarker is the content of PromotedFile.
type promotedMarker struct {
	Epoch uint64 `json:"epoch"`
}

// writeMarker writes the marker rel (a slash path below dataDir) durably:
// v as JSON, or an empty file for nil.
func writeMarker(dataDir, rel string, v any) error {
	var b []byte
	if v != nil {
		var err error
		if b, err = json.Marshal(v); err != nil {
			return err
		}
		b = append(b, '\n')
	}
	return writeDurable(abs(dataDir, rel), b)
}

// readMarker reports whether the marker rel exists, decoding it into v unless
// v is nil. A marker that cannot be read or decoded is an error, never
// "absent".
func readMarker(dataDir, rel string, v any) (bool, error) {
	b, err := readFile(abs(dataDir, rel)) // rides out a writer's rename on Windows
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if v != nil {
		if err := json.Unmarshal(b, v); err != nil {
			return false, fmt.Errorf("cluster: %s is not valid: %w", rel, err)
		}
	}
	return true, nil
}

// takeMarker removes the marker rel durably and reports whether it existed.
// An error other than "not there" is returned, and the marker then stays;
// (true, err) means it was removed but its directory could not be synced.
// It takes no lock: a caller that must read and remove it in one step uses
// takeMarkerInto.
func takeMarker(dataDir, rel string) (bool, error) {
	path := abs(dataDir, rel)
	err := retryTransient(func() error { return os.Remove(path) })
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if err := syncDir(filepath.Dir(path)); err != nil {
		return true, err
	}
	return true, nil
}

// takeMarkerInto reads the marker rel into v and removes it, both under one
// hold of the node lock, which is released before it returns: a writer
// of the marker that holds the node lock never meets it half taken, and a
// marker written after the take is never removed by it.
//
// A marker that can be read but not decoded is removed in the same hold
// too: took is true and bad is the decode error, with v holding whatever
// was decoded before it (json stops at the first error). err is a read or
// removal error; the marker then stays (took false), except that (took
// true, err) means it was removed but its directory could not be synced.
func takeMarkerInto(dataDir, rel string, v any) (took bool, bad, err error) {
	err = withNodeLock(dataDir, func() error {
		b, err := readFile(abs(dataDir, rel)) // rides out a writer's rename on Windows
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, v); err != nil {
			bad = fmt.Errorf("cluster: %s is not valid: %w", rel, err)
		}
		took, err = takeMarker(dataDir, rel)
		return err
	})
	return took, bad, err
}
