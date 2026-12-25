package store

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// movePrefix begins the name of the note in tmp/ that a site's files are being
// moved, followed by the site's view id and a random part.
const movePrefix = "move-"

// UpdateMoving is Update for settings that say where the site's files lie. move
// puts the files where the settings it is given want them. It runs under the
// lock the settings are written under, before they are, and once more with the
// settings as they were when it failed or they could not be written: then
// nothing changed.
//
// No order of the two helps when the process ends in between. See FinishMoves.
func (s *Store) UpdateMoving(site *Site, mutate func(*Meta) error, move func(Meta) error) error {
	return s.updateUntil(site, mutate, true, time.Time{}, move)
}

// moving is UpdateMoving's move from was to next, and write, which writes next.
// The caller holds the site lock.
func (s *Store) moving(viewID string, was, next Meta, move func(Meta) error, write func() error) error {
	if err := os.MkdirAll(s.tmpDir(), 0o755); err != nil {
		return err
	}
	note := filepath.Join(s.tmpDir(), movePrefix+viewID+"-"+randomSuffix())
	if err := os.WriteFile(note, nil, 0o644); err != nil {
		return err
	}
	err := move(next)
	if err == nil {
		err = write()
	}
	if err != nil {
		if back := move(was); back != nil {
			return errors.Join(err, fmt.Errorf("move the files back: %w", back)) // the note stays
		}
	}
	os.Remove(note)
	return err
}

// FinishMoves calls settle, which puts a site's files where its settings say,
// for every site whose files a process was moving when it ended. One that it
// fails for is there again the next time. It is for the start of the server,
// before anything writes: it takes a move under way for one that was cut off.
func (s *Store) FinishMoves(settle func(*Site) error) error {
	o, err := s.begin()
	if err != nil {
		return err
	}
	defer o.done()
	entries, err := os.ReadDir(s.tmpDir())
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	var failed []error
	for _, e := range entries {
		rest, ok := strings.CutPrefix(e.Name(), movePrefix)
		if !ok {
			continue
		}
		viewID, _, _ := strings.Cut(rest, "-")
		site, err := s.ByViewID(viewID)
		if err == nil && !site.Meta.Deleting() { // a deleted site's files go, wherever they lie
			err = settle(site)
		}
		if err != nil && !errors.Is(err, ErrNotFound) {
			failed = append(failed, fmt.Errorf("site %s: %w", viewID, err))
			continue
		}
		os.Remove(filepath.Join(s.tmpDir(), e.Name()))
	}
	return errors.Join(failed...)
}
