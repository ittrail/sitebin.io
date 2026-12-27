//go:build ee

package dbreplica

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/fsx"
)

// Replicas nobody can vouch for.
//
// A version of Sitebin that knows no records copies a database's files again, or
// runs its project on them, while the record beside them still says that the
// replica is the copy and that the files are left out. A take-over that is cut
// when another node becomes the writer leaves the replica anywhere between the
// two places. Gone by its record, a follower would delete the newer files, and a
// writer would put the old replica in their place.
//
// So such a replica goes out of use. Its data stays, named by Old, until whoever
// runs the databases has asked what it holds. Nothing here starts or removes
// anything, and a site of which something cannot be told stays as it is: its
// records are asked about first, all of them, and only then changed. Each step
// may be cut; the same call does the rest.

// databaseFile is in every data folder of a MySQL server.
const databaseFile = "mysql.ibd"

// SiteErrors says of which sites StartOver or Interrupted could not do all. What
// this node has of their databases is not known until it could: whoever would
// copy, hand out, start or delete one must not go by its records. An error of
// another type says that of every site.
type SiteErrors map[string]error

func (e SiteErrors) Error() string {
	var all []string
	for _, site := range slices.Sorted(maps.Keys(e)) {
		all = append(all, "site "+site+": "+e[site].Error())
	}
	return strings.Join(all, "; ")
}

func (e SiteErrors) Unwrap() []error { return slices.Collect(maps.Values(e)) }

// StartOver makes no replica from before count any more, because an older version
// of Sitebin ran on this node in between.
//
// On a follower, and on one that was made the writer and has not run as such, no
// record is believed: the files are copied again, and so is the database.
//
// writer says that the node has been the writer meanwhile. Then a database's
// folder in the site's files decides. With nothing in it nobody ran on it, and
// the record stays: the take-over goes on. Otherwise ran says for a record whether
// the files are the database, because the project was started on this node since that
// became the writer, or because there is no other copy to choose. If not, nobody
// knows which one is the newer, and the record says that neither is: a person
// decides. And it says whether the site is static, with no database any more: no
// take-over goes on for it.
func StartOver(dataDir string, writer bool, ran func(site string, r Record) (files, static bool, err error)) error {
	return eachSite(dataDir, func(site string) error { return StartOverSite(dataDir, site, writer, ran) })
}

// StartOverSite is StartOver for one site.
func StartOverSite(dataDir, site string, writer bool, ran func(site string, r Record) (files, static bool, err error)) error {
	return outOfUse(dataDir, site, func(root *os.Root, recs []Record) (out []over, err error) {
		for _, r := range recs {
			o := over{Record: r, reason: ReasonOlderVersion, writer: writer}
			if writer {
				nothing, err := nothingIn(root, filesPath(site, r.Folder))
				if err != nil {
					return nil, err
				}
				static := false
				if o.files, static, err = ran(site, r); err != nil {
					return nil, fmt.Errorf("dbreplica: whether the project ran on this node cannot be told: %w", err)
				}
				if nothing && !static {
					continue
				}
			}
			out = append(out, o)
		}
		return out, nil
	})
}

// Interrupted takes the replicas out of use that a follower must not go by: one
// whose take-over began, on this node as the writer, and was cut before the
// record went, and one that is in use and not there. Another node is the writer
// now, so the take-over does not go on. The replica may hold what no other node
// has; one that lies in the site's files already, where the next copy of the site
// would replace it, is moved back beside its record.
//
// It is for a follower's start, before the site is copied and with no container
// of the node's own running.
func Interrupted(dataDir string) error {
	return eachSite(dataDir, func(site string) error { return InterruptedSite(dataDir, site) })
}

// InterruptedSite is Interrupted for one site.
func InterruptedSite(dataDir, site string) error {
	return outOfUse(dataDir, site, func(root *os.Root, recs []Record) (out []over, err error) {
		for _, r := range recs {
			gone := false
			if r.Use == UseReplica {
				there, err := isFolder(root, DataPath(site, r.Folder, r.Data))
				if err != nil {
					return nil, err
				}
				gone = !there
			}
			if gone || r.Taking != 0 {
				out = append(out, over{Record: r, reason: ReasonInterrupted})
			}
		}
		return out, nil
	})
}

// eachSite runs do for every site this node has a folder for. The others do not
// wait for one that fails.
func eachSite(dataDir string, do func(site string) error) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	sites, err := folders(root, Dir, ValidSite)
	root.Close()
	if err != nil {
		return err
	}
	failed := SiteErrors{}
	for _, site := range sites {
		if err := do(site); err != nil {
			failed[site] = err
		}
	}
	if len(failed) > 0 {
		return failed
	}
	return nil
}

// over is a record whose replica goes out of use, if it has one.
type over struct {
	Record
	reason Reason
	writer bool // the node is the writer, and another copy does not come
	files  bool // the site's files are the database

	there   bool // the replica is in its place
	back    bool // it is in the site's files
	earlier bool // so is the copy that Old names
}

func outOfUse(dataDir, site string, which func(root *os.Root, recs []Record) ([]over, error)) error {
	defer LockCopies(site)()
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	recs := siteRecords(root, site)
	if recs.Err != nil {
		return recs.Err
	}
	all, err := which(root, recs.Records)
	if err != nil {
		return err
	}
	for i := range all {
		if err := all[i].look(root, site); err != nil {
			return err
		}
	}
	for _, o := range all {
		if err := o.save(dataDir, root, site); err != nil {
			return err
		}
	}
	return nil
}

// look finds out where the copies are that the record names.
func (o *over) look(root *os.Root, site string) (err error) {
	if o.Data == "" {
		return nil
	}
	data := DataPath(site, o.Folder, o.Data)
	if o.there, err = isFolder(root, data); err != nil {
		return err
	}
	if !o.there && o.Taking != 0 && !o.writer {
		if o.back, err = isDatabase(root, filesPath(site, o.Folder)); err != nil {
			return err
		}
		if o.back {
			// The take-over leaves at most an empty file where the replica was.
			if free, err := nothingIn(root, data); err != nil {
				return err
			} else if !free {
				return fmt.Errorf("dbreplica: %s is in the way of the copy in %s", data, filesPath(site, o.Folder))
			}
		}
	}
	if o.Old != "" && (o.there || o.back) {
		o.earlier, err = isFolder(root, DataPath(site, o.Folder, o.Old))
	}
	return err
}

// save writes what is left of the record. Everything that is known of the replica
// goes, so that nothing goes by it.
func (o over) save(dataDir string, root *os.Root, site string) error {
	now := time.Now().UTC()
	if o.back {
		if err := moveBack(root, filesPath(site, o.Folder), DataPath(site, o.Folder, o.Data)); err != nil {
			return err
		}
	}
	r := Record{Folder: o.Folder, Service: o.Service, Files: o.files, State: Seeding, Reason: o.reason,
		Old: o.Old, OldSince: o.OldSince, Since: o.Since,
		Seeds: o.Seeds, Again: o.Again, SeedsOf: o.SeedsOf, LimitMB: o.LimitMB}
	replica := o.Use == UseReplica || o.Data != ""
	switch {
	case o.writer:
		r.State = None
	case !replica && o.State == None:
		r.State, r.Reason = o.State, o.Reason // there is none, for a reason that still stands
	}
	if replica || r.State != o.State || r.Reason != o.Reason {
		r.Since = now
	}
	if o.there || o.back {
		if o.earlier {
			// The record has room for one.
			k := Kept{Why: ReasonReplaced, Waits: true, Since: o.OldSince}
			if k.Since.IsZero() {
				k.Since = now
			}
			if err := Keep(dataDir, site, o.Folder, o.Old, k.Noted(now)); err != nil {
				return err
			}
		}
		r.Old, r.OldSince = o.Data, now
	}
	_, err := Save(dataDir, site, r)
	return err
}

// moveBack puts a copy that is in a site's files into its place beside the
// record. At most an empty file is there.
func moveBack(root *os.Root, from, to string) error {
	if err := remove(root, to); err != nil {
		return err
	}
	if err := retry(func() error { return root.Rename(from, to) }); err != nil {
		return fmt.Errorf("dbreplica: the copy in the site's files cannot be moved back: %w", err)
	}
	// The file system may count it in the storage limit of the site's files.
	if err := fsx.Out(root, to); err != nil {
		slog.Warn("dbreplica: a copy that was moved back still counts in its site's limit", "copy", to, "err", err)
	}
	return cmp.Or(syncDir(root, path.Dir(to)), syncDir(root, path.Dir(from)))
}

// filesPath is a root folder of a site's files.
func filesPath(site, folder string) string { return path.Join("sites", site, "files", folder) }

// isDatabase reports whether rel is a folder with a MySQL server's data.
func isDatabase(root *os.Root, rel string) (bool, error) {
	if is, err := isFolder(root, rel); err != nil || !is {
		return false, err
	}
	is := false
	_, err := present(root, path.Join(rel, databaseFile), func() error {
		fi, err := root.Lstat(path.Join(rel, databaseFile))
		is = err == nil && fi.Mode().IsRegular()
		return err
	})
	return is, err
}

// nothingIn reports whether rel has no file that is not empty: it is missing, or
// has folders and empty files only, or is itself an empty file, which keeps the
// place of a folder.
func nothingIn(root *os.Root, rel string) (bool, error) {
	var fi fs.FileInfo
	there, err := present(root, rel, func() (err error) {
		fi, err = root.Lstat(rel)
		return err
	})
	if err != nil || !there {
		return err == nil, err
	}
	if !fi.IsDir() {
		return fi.Mode().IsRegular() && fi.Size() == 0, nil
	}
	something := false
	var unread error
	fs.WalkDir(root.FS(), rel, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			var fi fs.FileInfo
			if fi, err = e.Info(); err == nil && fi.Size() > 0 {
				something = true
				return fs.SkipAll
			}
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			unread = cmp.Or(unread, err) // another folder may say enough
		}
		return nil
	})
	if something {
		return false, nil
	}
	if unread != nil {
		return false, fmt.Errorf("dbreplica: %w", unread)
	}
	return true, nil
}
