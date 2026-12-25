package store

import (
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// BackupMarkFile is the name, in the data directory, of the note the last
// complete `sitebin backup` leaves: when it finished, how many entries it
// archived and how many bytes it wrote. The operator's health view reads it;
// nothing else does. The backup itself never archives it, so a restored
// instance does not claim a backup it never made.
const BackupMarkFile = "backup-last.json"

// BackupMark is that note.
type BackupMark struct {
	At      time.Time `json:"at"`
	Entries int       `json:"entries"`
	Skipped int       `json:"skipped"`
	// Bytes is the size of the compressed archive as written — the size of
	// the file the backup produced, wherever its output went.
	Bytes int64 `json:"bytes"`
	// NoFiles are the sites the backup holds without their files, and
	// NoRepository those it holds without their Git repository.
	NoFiles      []BackupGap `json:"no_files,omitempty"`
	NoRepository []BackupGap `json:"no_repository,omitempty"`
}

// BackupGap is a site a backup does not hold a part of.
type BackupGap struct {
	Site string `json:"site"` // the view ID
	Why  string `json:"why"`
	// Since is when the first of the backups in a row ended that do not hold
	// it: the last one that does goes one day, and nothing is left of that
	// part of the site then.
	Since time.Time `json:"since"`
}

// CountFrom sets since when m's gaps last, with last as the note before m.
func (m *BackupMark) CountFrom(last BackupMark) {
	count := func(gaps, before []BackupGap) {
		for i := range gaps {
			gaps[i].Since = m.At
			for _, b := range before {
				if b.Site == gaps[i].Site && !b.Since.IsZero() {
					gaps[i].Since = b.Since
				}
			}
		}
	}
	count(m.NoFiles, last.NoFiles)
	count(m.NoRepository, last.NoRepository)
}

// WriteBackupMark records m in dataDir, replacing the previous note in one
// rename, so a reader never sees half of one.
func WriteBackupMark(dataDir string, m BackupMark) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, ".backup-last-*.tmp")
	if err != nil {
		return err
	}
	name := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(name)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Chmod(name, 0o644); err != nil {
		os.Remove(name)
		return err
	}
	if err := os.Rename(name, filepath.Join(dataDir, BackupMarkFile)); err != nil {
		os.Remove(name)
		return err
	}
	return nil
}

// ReadBackupMark returns the last complete backup's note; ok is false when no
// backup has left one.
func ReadBackupMark(dataDir string) (m BackupMark, ok bool, err error) {
	b, err := os.ReadFile(filepath.Join(dataDir, BackupMarkFile))
	if errors.Is(err, fs.ErrNotExist) {
		return BackupMark{}, false, nil
	}
	if err != nil {
		return BackupMark{}, false, err
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return BackupMark{}, false, err
	}
	return m, true, nil
}
