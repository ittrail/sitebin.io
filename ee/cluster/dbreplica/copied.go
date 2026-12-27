//go:build ee

package dbreplica

import (
	"errors"
	"os"
	"slices"
	"time"
)

// NoteCopied is for a node on which nobody keeps replicas. A complete copy of the
// site's files was applied here, which had the root folders copied and left out
// leftOut: the records of the site say so then. Without that the node would hold
// the site back once it is the writer, for a database it has.
//
// It ends a replica in the same write. Nothing feeds one here, so the files are the
// newer copy, and a take-over must neither wait for the replica nor put it in their
// place. It stays beside the record as the copy that was replaced (Record.Old).
//
// A folder that the writer does not have, or has empty, is no copy, and there is
// nothing to wait for either (ReasonEmpty). A record that leaves its folder out of
// the copy is not changed, nor one whose folder went here meanwhile, nor one that
// cannot be read, which is an error; the others are changed all the same.
func NoteCopied(dataDir, site string, copied, leftOut []string) error {
	defer LockCopies(site)()
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	s := siteRecords(root, site)
	errs := []error{s.Err}
	for _, r := range s.Records {
		if r.Exclude || slices.Contains(leftOut, r.Folder) {
			continue
		}
		replica := r.Use == UseReplica
		none := !replica && (r.Reason == ReasonEmpty || r.Reason == ReasonNoCopy)
		if there := slices.Contains(copied, r.Folder); !there {
			if !replica && (r.Files || r.Reason == ReasonEmpty) {
				continue
			}
			r.Files, r.State, r.Reason = false, None, ReasonEmpty
		} else {
			if r.Files && !none && !replica {
				continue
			}
			if here, err := isFolder(root, filesPath(site, r.Folder)); err != nil || !here {
				errs = append(errs, err)
				continue
			}
			if r.Files = true; none || replica {
				r.State, r.Reason = None, ""
			}
		}
		if replica {
			if err := endReplica(dataDir, root, site, &r); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		_, err := Save(dataDir, site, r)
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

// endReplica names the replica in use as the copy that was replaced. The record has
// room for one, so the one before becomes a kept copy. The caller holds LockCopies,
// and saves r.
func endReplica(dataDir string, root *os.Root, site string, r *Record) error {
	now := time.Now().UTC().Truncate(time.Second)
	if r.Old != "" {
		there, err := isFolder(root, DataPath(site, r.Folder, r.Old))
		if err != nil {
			return err
		}
		if there {
			k := Kept{Why: ReasonReplaced, Waits: true, Since: r.OldSince}
			if k.Since.IsZero() {
				k.Since = now
			}
			if err := Keep(dataDir, site, r.Folder, r.Old, k.Noted(now)); err != nil {
				return err
			}
		}
	}
	r.Use, r.Old, r.OldSince, r.Data, r.Since = UseFiles, r.Data, now, "", now
	return nil
}

// LeaveNothingOut has every database of this node copied with its site's files,
// for a node that runs no containers: nothing feeds its replicas, so it would have
// neither a current replica nor the files. A replica stays in use until such a copy
// is complete (NoteCopied). An error means that a site may be left out still.
func LeaveNothingOut(dataDir string) error {
	return eachSite(dataDir, func(site string) error {
		defer LockCopies(site)()
		root, err := open(dataDir, site)
		if err != nil {
			return err
		}
		defer root.Close()
		s := siteRecords(root, site)
		errs := []error{s.Err}
		for _, r := range s.Records {
			if r.Exclude {
				r.Exclude = false
				_, err := Save(dataDir, site, r)
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	})
}

// Uncopied names the sites with a database that is copied with their files, and
// of which the records do not say that such a copy is complete and in use. An error
// means that there may be more.
func Uncopied(dataDir string) (sites []string, err error) {
	all, err := List(dataDir)
	for site, s := range all {
		if slices.ContainsFunc(s.Records, func(r Record) bool { return !r.Exclude && (!r.Files || r.Use == UseReplica) }) {
			sites = append(sites, site)
		}
	}
	slices.Sort(sites)
	return sites, err
}
