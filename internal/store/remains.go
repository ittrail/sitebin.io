package store

import (
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/dbdump"
	"github.com/ittrail/sitebin.io/internal/fsx"
)

// A delete removes everything beside meta.json first and meta.json last, so
// there is never a folder with files and no meta.json, which nobody could
// find or delete again. From its first step on the site carries a lock with
// the author LockByDelete: every gate that refuses a locked site refuses it,
// and it is served to nobody. What cannot be removed (a folder that belongs
// to another user of the system) keeps the site in that state; the cleanup
// sweep tries again until it is gone.
//
// It is a lock only in that sense. It holds no evidence: it does not stop a
// delete, an account's deletion or the retention of a log, and nothing lifts
// or replaces it.

// LockByDelete is the author of the lock a deleted site carries until its
// last file is gone.
const LockByDelete = "delete"

// Deleting reports whether the site was deleted and some of it is still
// there.
func (m Meta) Deleting() bool { return m.Locked != nil && m.Locked.By == LockByDelete }

// Held reports whether the site carries a lock that somebody placed on it: any
// but the one of an unfinished delete.
func (m Meta) Held() bool { return m.IsLocked() && !m.Deleting() }

// DeletableBy reports whether an account may delete the site: its own, and a
// deleted one of which nobody knows any more whose it was (leftover.go). The
// account names it, and there is nothing to lose.
func (m Meta) DeletableBy(account string) bool {
	return m.OwnerAccountID == account || m.OwnerAccountID == "" && m.Deleting()
}

// ErrRemains answers a delete that could not remove everything: the site
// stays, deleted (Meta.Deleting). Surfaces show the owner RemainsError's
// message.
var ErrRemains = errors.New("the site was deleted, but not everything of it could be removed")

// RemainsError is ErrRemains with the lock the site carries now and what
// stopped the removal.
type RemainsError struct {
	Lock *SiteLock
	Err  error

	news bool // the site did not say so before
}

func (e *RemainsError) Error() string { return LockedMessage(e.Lock) }

// Brief is Error for a caller that may not read the site: it names no folder.
func (e *RemainsError) Brief() string { return LockedBrief(e.Lock) }

// Kinds is err for the server's log: what went wrong, with no name of a file
// or folder of a site's (fsx.Kinds).
func Kinds(err error) string {
	return fsx.Kinds(err, ErrUnreadable, ErrReadOnly, ErrRemains, ErrLocked, ErrNotFound, ErrNotOwner, ErrFollower)
}

// log tells the operator which site it is, and of what kind the trouble. What
// is in the way is a name of the customer's: the site itself says it, in
// `sitebin list` and the instance register, and it goes with the site.
func (e *RemainsError) log(site *Site) {
	slog.Error("a deleted site keeps files that cannot be removed; the cleanup sweep tries again, and `sitebin list` says what is in the way",
		"id", site.ViewID, "owner", site.Meta.OwnerAccountID, "deleted_at", e.Lock.At, "err", Kinds(e.Err))
}

func (e *RemainsError) Is(target error) bool { return target == ErrRemains }
func (e *RemainsError) Unwrap() error        { return e.Err }

const (
	reasonRemoving = "its files are being removed"
	reasonRemains  = "not everything could be removed yet"
	// reasonNoSettings is for a folder that is kept because nobody can say
	// what it is (leftover.go).
	reasonNoSettings = "files of it are still here without its settings, and only the operator can say what they are"
)

// markDeleted turns m into what a deleted site's meta.json says until its
// folder is gone, which can take for ever: only what ends the delete. That is
// whose site it was, how it is found, the password that deletes it again, and
// that it had containers (reclaim). Whom it told of a form, who else managed
// it and every other setting goes. Its addresses are free from then on, and so
// is the site it ran a test with, or was the other version of.
func markDeleted(m *Meta, reason string) {
	was, at := *m, time.Now().UTC()
	if was.Deleting() {
		at = was.Locked.At
	}
	*m = Meta{
		ID: was.ID, EditID: was.EditID, EditPasswordHash: was.EditPasswordHash,
		Mode: was.Mode, OwnerAccountID: was.OwnerAccountID, CustomDomains: []string{},
		Locked:    &SiteLock{At: at, By: LockByDelete, Reason: CleanLockReason(reason)},
		CreatedAt: was.CreatedAt, UpdatedAt: was.UpdatedAt,
	}
	if was.Container != nil {
		m.Container = &ContainerMeta{}
	}
}

// removeSite removes the site with metadata m: its links, its folder and
// meta.json last of all. When something stays, the site stays too, marked,
// and the error is a *RemainsError. site.Meta then says so.
func (o *op) removeSite(site *Site, m Meta) error {
	was := m
	if !m.Deleting() {
		markDeleted(&m, reasonRemoving)
		// A full disk must not stop a delete: when this cannot be written,
		// the removal makes the room for the mark it may need at its end.
		if err := writeMeta(site.dir, m); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("delete site: could not be marked before its files go", "id", site.ViewID, "err", err)
		}
	}
	o.unlinkSite(site, was)
	err := removeBesideMeta(site.dir)
	// What backups wrote of its databases is the site's too.
	for _, d := range []string{dbdump.Dir, dbdump.PendingDir} {
		err = errors.Join(err, removeUnlocked(filepath.Join(o.s.root, d, site.ViewID)))
	}
	if err == nil {
		// The edit link before meta.json: an index that names a site which is not
		// there means that the sites are lost (CheckSites).
		edit := editIndexName + "/" + site.EditID
		if err = o.unlink(edit); err == nil {
			if err = removeMetaAndFolder(site.dir); err == nil {
				return nil
			}
			err = errors.Join(err, o.link(edit, site.ViewID)) // the site stays, and is found
		}
	}
	left := whatKeeps(site.dir, err)
	reason := reasonRemains
	if left != "" {
		reason += ": " + left
	}
	markDeleted(&m, reason)
	site.Meta = m
	if now, rerr := readMeta(site.dir); rerr == nil && now.Deleting() && now.Locked.Reason == m.Locked.Reason {
		return &RemainsError{Lock: m.Locked, Err: err} // nothing new to write, or to say
	}
	if werr := writeMeta(site.dir, m); werr != nil {
		err = errors.Join(err, werr)
	}
	return &RemainsError{Lock: m.Locked, Err: err, news: true}
}

// unlinkSite removes the links of the site's domains and addresses, which its
// metadata was names. One of them may have become another site's since: a link
// that leads elsewhere stays. The metadata of a deleted site names none, and
// a delete that was cut off may have left some, so they are looked for.
func (o *op) unlinkSite(site *Site, was Meta) {
	s := o.s
	info, err := os.Stat(site.dir)
	if err != nil {
		return // gone; the links dangle, and the sweep prunes them
	}
	var links []string
	if was.Deleting() {
		links, _ = s.linksIn(s.domainIndexDir(), s.addressIndexDir()) // one that cannot be read is the sweep's to report
	}
	for _, d := range was.CustomDomains {
		links = append(links, s.addrLink(d))
	}
	for _, a := range was.Addresses {
		if a.Label != "" {
			links = append(links, filepath.Join(s.addressIndexDir(), a.Label))
		}
	}
	for _, link := range links {
		if leadsTo(link, info) {
			o.dropLink(link)
		}
	}
}

// removing, when a test sets it, is told each path removeBesideMeta removes,
// just before it goes.
var removing func(path string)

// removeBesideMeta removes everything in a site's folder but its meta.json,
// and goes on past what cannot be removed.
func removeBesideMeta(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var errs []error
	for _, e := range entries {
		if e.Name() == filepath.Base(metaPath(dir)) {
			continue
		}
		if removing != nil {
			removing(filepath.Join(dir, e.Name()))
		}
		if err := removeUnlocked(filepath.Join(dir, e.Name())); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// removeMetaAndFolder removes meta.json and then the folder, which holds
// nothing else. An error says that something came into it meanwhile.
func removeMetaAndFolder(dir string) error {
	for _, p := range []string{metaPath(dir), dir} {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// whatKeeps names what kept a site's folder from being removed, as its owner
// knows it: by its path in the content. "" when nothing can be named.
func whatKeeps(dir string, err error) string {
	root, oerr := os.OpenRoot(dir)
	if oerr != nil {
		return ""
	}
	defer root.Close()
	var kept *fs.PathError
	p := ""
	if errors.As(fsx.CheckRemove(root, "."), &kept) {
		p = kept.Path
	} else if errors.As(err, &kept) {
		rel, rerr := filepath.Rel(dir, kept.Path)
		if rerr != nil || rel == "." || !filepath.IsLocal(rel) {
			return ""
		}
		p = filepath.ToSlash(rel)
	}
	return ownersPath(p)
}

// ownersPath is p, a path in a site's folder, as the site's owner knows it.
func ownersPath(p string) string {
	if p == "" {
		return ""
	}
	for _, own := range []string{"files", rawDirName} {
		if p == own {
			return "/"
		}
		p = strings.TrimPrefix(p, own+"/")
	}
	return cutPath(p)
}
