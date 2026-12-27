//go:build ee

package dbreplica

import (
	"encoding/json"
	"fmt"
	"path"
	"time"
)

// How long a kept copy stays, counted from when it went out of use.
const (
	KeepForDecision = 30 * 24 * time.Hour // one that waits for a person's decision
	KeepReplaced    = 7 * 24 * time.Hour  // one that the site's owner replaced by a restore, a reset or an import
	NoticeBefore    = 7 * 24 * time.Hour  // the mail that says so comes this long before the end of one that waits
	LongestWait     = 7 * 24 * time.Hour  // and a copy waits this long past its end for a mail that cannot be sent
)

// Planned is the day the copy is to be deleted. Something that kept it past that
// leaves it as long as the mail comes before the end, so that somebody can still
// decide. It is zero while nobody knows since when the copy is out of use.
func (k Kept) Planned() time.Time {
	if k.Since.IsZero() {
		return time.Time{}
	}
	end := k.Since.Add(KeepReplaced)
	if k.Waits {
		end = k.Since.Add(KeepForDecision)
	}
	if freed := k.Freed.Add(NoticeBefore); !k.Freed.IsZero() && freed.After(end) {
		return freed
	}
	return end
}

// Ends is when the copy goes as things are. One that waits has NoticeBefore from
// the mail on, and LongestWait past its day at most, with a mail or without.
func (k Kept) Ends() time.Time {
	end := k.Planned()
	if !k.Waits || end.IsZero() {
		return end
	}
	latest := end.Add(LongestWait)
	if k.Warned.IsZero() {
		return latest
	}
	if mail := k.Warned.Add(NoticeBefore); mail.After(end) {
		end = mail
	}
	if end.After(latest) {
		return latest
	}
	return end
}

// Warn reports whether the operator is to be told of the copy's end by now: that
// it is near, or that the copy stays because it is the only one, which is said
// again from time to time.
func (k Kept) Warn(now time.Time) bool {
	if !k.Waits || k.Since.IsZero() || k.Stay != "" && k.Stay != ReasonOnlyCopy {
		return false
	}
	if k.Warned.IsZero() {
		return !now.Before(k.Planned().Add(-NoticeBefore))
	}
	return k.Stay == ReasonOnlyCopy && !now.Before(k.Warned.Add(KeepForDecision))
}

// Over reports whether the copy's time is over and nothing is known to keep it.
// Whoever removes it asks first whether that still holds.
func (k Kept) Over(now time.Time) bool {
	return k.Stay == "" && !k.Since.IsZero() && !now.Before(k.Ends())
}

// Noted is k for a copy that gets its note at now and may have been out of use for
// long. Until then only the database's record named it, and nobody was told: when
// its time is nearly over, or is, it has as long left as one that something had
// kept until now.
func (k Kept) Noted(now time.Time) Kept {
	if k.Waits && !now.Before(k.Planned().Add(-NoticeBefore)) {
		k.Freed = now
	}
	return k
}

// UpdateKept changes the note of a kept copy, and answers it as it is then. The
// change is made to what the note says now, or to that of a copy that waits, with
// no date, when there is none that says anything. It is durable once there is no
// error. A note that cannot be read, and a copy that is not there, are errors, and
// nothing is written.
//
// The caller holds LockCopies.
func UpdateKept(dataDir, site, folder, name string, change func(*Kept)) (Kept, error) {
	if !ValidKept(name) {
		return Kept{}, fmt.Errorf("dbreplica: %q does not name a kept copy", name)
	}
	root, err := open(dataDir, site, folder)
	if err != nil {
		return Kept{}, err
	}
	defer root.Close()
	there, err := isFolder(root, path.Join(Dir, site, folder, name))
	if err != nil {
		return Kept{}, err
	}
	if !there {
		return Kept{}, fmt.Errorf("dbreplica: %s/%s has no copy %s", site, folder, name)
	}
	k, ok, err := readNote(root, site, folder, name)
	if err != nil {
		return Kept{}, err
	}
	if !ok {
		k = Kept{Waits: true}
	}
	k.Folder, k.Name = folder, name
	change(&k)
	b, err := json.Marshal(k)
	if err != nil {
		return Kept{}, err
	}
	if _, err := writeDurable(root, notePath(site, folder, name), append(b, '\n')); err != nil {
		return Kept{}, err
	}
	return k, nil
}
