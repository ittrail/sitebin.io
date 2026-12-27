//go:build ee

package cluster

import (
	"cmp"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// `sitebin cluster replica forget`: a person decides what no node can.
//
//   - forget <site>, on the writer: neither the site's files nor a replica that
//     is taken over have its database, so the node holds the site back (held.go).
//     The person says that it may start all the same, with what its folder has.
//     The other nodes then take that, and delete what they have.
//   - use <site> <copy>, on the writer (use.go): a copy that is out of use becomes
//     the database, and the one that is there is kept in its place.
//   - forget <site> <copy>, on any node: a copy that is out of use, and may hold
//     what no other copy has, is removed.

// errNotHeld is forget's refusal for a site that is not held back.
var errNotHeld = errors.New("is not held back: every database of it is complete here, and there is nothing to forget")

func cliReplica(dataDir string, read ComposeServices, env ext.CommandEnv, out io.Writer, args []string) error {
	if len(args) > 0 && (args[0] == "off" || args[0] == "on") {
		if len(args) != 2 {
			return usageErr("replica %s takes a site", args[0])
		}
		site := strings.TrimPrefix(args[1], "site/")
		if !dbreplica.ValidSite(site) {
			return usageErr("%q is not a site id", oneLine(args[1]))
		}
		return switchReplicas(dataDir, site, args[0] == "on", out)
	}
	if len(args) > 0 && args[0] == "use" {
		rest, err := parseFlagsAnywhere("replica use", args[1:], func(*flag.FlagSet) {})
		if err != nil {
			return err
		}
		if len(rest) != 2 {
			return usageErr("replica use takes a site and one of its copies; sitebin cluster status names them")
		}
		site, folder, name, err := copyArgs(rest[0], rest[1])
		if err != nil {
			return err
		}
		return useCopy(dataDir, site, folder, name, env, out)
	}
	if len(args) == 0 || args[0] != "forget" {
		return usageErr("replica takes off, on, use or forget")
	}
	var force bool
	rest, err := parseFlagsAnywhere("replica forget", args[1:], func(fs *flag.FlagSet) { fs.BoolVar(&force, "force", false, "") })
	if err != nil {
		return err
	}
	if len(rest) == 0 || len(rest) > 2 {
		return usageErr("replica forget takes a site, or a site and one of its copies")
	}
	site := strings.TrimPrefix(rest[0], "site/") // as the log writes it
	if !dbreplica.ValidSite(site) {
		return usageErr("%q is not a site id; sitebin cluster status names the sites that are held back", oneLine(rest[0]))
	}
	if len(rest) == 1 {
		return forgetDatabases(dataDir, site, read, force, env, out)
	}
	_, folder, name, err := copyArgs(site, rest[1])
	if err != nil {
		return err
	}
	return forgetCopy(dataDir, site, folder, name, force, env, out)
}

// copyArgs are a site and one of its copies as somebody wrote them: the copy with
// its folder before it, or folder is "".
func copyArgs(of, copy string) (site, folder, name string, err error) {
	site = strings.TrimPrefix(of, "site/")
	if !dbreplica.ValidSite(site) {
		return "", "", "", usageErr("%q is not a site id", oneLine(of))
	}
	folder, name, inFolder := strings.Cut(copy, "/")
	if !inFolder {
		folder, name = "", copy
	}
	if !dbreplica.ValidKept(name) || inFolder && !dbreplica.ValidFolder(folder) {
		return "", "", "", usageErr("%q is not a copy that is out of use; its name begins with kept-", oneLine(copy))
	}
	return site, folder, name, nil
}

// forgetDatabases lets a site start without the databases this writer has no
// copy of.
func forgetDatabases(dataDir, site string, read ComposeServices, force bool, env ext.CommandEnv, out io.Writer) error {
	if _, err := NewStateStore(dataDir).Current(); err != nil {
		return mapNoCluster(err)
	}
	w, err := CLIWrites(dataDir) // the writer only, and not during a switchover
	if err != nil {
		return err
	}
	if w.Finish == nil {
		return ErrNoCluster
	}
	done := false
	defer func() {
		if !done {
			w.Finish()
		}
	}()
	lost, taking, unread, err := lostDatabases(dataDir, site, read)
	if err != nil {
		return err
	}
	if unread != nil && len(lost) == 0 {
		return fmt.Errorf("what site %s has cannot be read, and is held back until it can: %w; repair that on this node first", site, unread)
	}
	if err := refuseLockedSite(dataDir, site, true, force); err != nil {
		return err
	}
	if len(lost) == 0 {
		if len(taking) > 0 {
			return fmt.Errorf("site %s: this node has a complete copy of its database, which is still being moved into the site's files; `sitebin cluster status` says what it waits for. Nothing to forget", site)
		}
		return fmt.Errorf("site %s %w", site, errNotHeld)
	}
	copies, err := describeLost(dataDir, lost, taking, out)
	if err != nil {
		return err
	}
	for _, h := range lost {
		if h.Folder != "" {
			if err := refuseWanted(dataDir, site, h.Folder); err != nil {
				return err
			}
		}
	}
	off := func(h HeldSite) bool { return h.Reason == dbreplica.ReasonContainersOff }
	static := func(h HeldSite) bool { return h.Reason == dbreplica.ReasonNoContainerSite }
	whole := func(h HeldSite) bool { return off(h) || static(h) }
	if slices.ContainsFunc(lost, static) {
		fmt.Fprintln(out, "The site runs no containers. With forget it goes out as it is, and this node keeps its copy of the database: a project that the site gets again does not have it.")
	}
	if slices.ContainsFunc(lost, func(h HeldSite) bool { return !static(h) }) {
		fmt.Fprintln(out, "forget lets the site's project start with that. The other nodes then take it as the site's database, and delete the copies they have.")
	}
	if slices.ContainsFunc(lost, off) {
		fmt.Fprintln(out, "With SITEBIN_CONTAINERS on, this node moves its complete copy into the site's files by itself: to have that one, answer no.")
	}
	if slices.ContainsFunc(lost, func(h HeldSite) bool { return !whole(h) && h.Files > 0 }) {
		fmt.Fprintln(out, "If the files that are here are not the whole database, answer no, put the whole one there first, with the project stopped, and run the command again.")
	}
	if slices.ContainsFunc(lost, func(h HeldSite) bool { return !whole(h) && h.Files == 0 }) {
		fmt.Fprintln(out, "If another node still has the data, do not go on: stop this node and run `sitebin cluster promote --accept-loss` on that one. Everything written here since that node's last copy is then lost, on every site.")
	}
	if err := askYes(env.Stdin, out, "forget the database"); err != nil {
		return err
	}

	if err := refuseLockedSite(dataDir, site, true, force); err != nil {
		return err
	}
	now := time.Now()
	for _, h := range lost {
		// What the question said must still be so.
		again, _, _, err := lostDatabases(dataDir, site, read)
		if err != nil {
			return err
		}
		if !slices.ContainsFunc(again, func(o HeldSite) bool { return o.Folder == h.Folder && o.Reason == h.Reason }) {
			return fmt.Errorf("%s changed in the meantime: run the command again", h.name())
		}
		for _, step := range forgetSteps(dataDir, h, now) {
			if err := w.Check(); err != nil {
				return fmt.Errorf("%w; run the command again once it can go on", err)
			}
			if err := step(); err != nil {
				return fmt.Errorf("%s could not be forgotten completely: %w; run the command again", h.name(), err)
			}
		}
		then := "the project may start without it"
		if static(h) {
			then = "the site goes out as it is"
		} else if h.Files > 0 {
			then = "the project may start with the files that are here"
		}
		fmt.Fprintf(out, "%s is forgotten: %s.\n", h.name(), then)
	}
	sayKept(dataDir, site, copies, out)
	if unread != nil {
		fmt.Fprintf(out, "the site is held back all the same until what it has can be read: %s\n", oneLine(unread.Error()))
	}
	w.Observe(store.SiteUnit(site), true)
	done = true
	if err := w.Finish(); err != nil {
		return fmt.Errorf("the database is forgotten, but the running node could not be told; it finds out by itself within a minute: %w", err)
	}
	return nil
}

// lostDatabases are the site's databases that nothing brings into its files on
// this node, and the ones that are held back only until their replica is taken
// over. unread is why the site's meta.json cannot be read: then the records
// alone are known. Everything else that cannot be read is an error, since a
// person must know what there is to give up.
func lostDatabases(dataDir, site string, read ComposeServices) (lost, taking []HeldSite, unread, err error) {
	r, err := openHolds(dataDir, read)
	if err != nil {
		return nil, nil, nil, err
	}
	defer r.close()
	m, _, unread := siteMeta(r.root, site)
	held, err := r.held(site, m)
	if err != nil {
		return nil, nil, nil, fmt.Errorf("what this node has of the databases of site %s cannot be read: %w; repair that on this node first", site, err)
	}
	off := false
	for _, h := range held {
		if h.Reason != dbreplica.ReasonTakingOver {
			lost = append(lost, h)
			continue
		}
		if !off {
			p, err := LoadPeers(dataDir) // where the node says what it runs with
			if err != nil {
				return nil, nil, nil, err
			}
			if off = p.ContainersOff; !off {
				taking = append(taking, h)
				continue
			}
		}
		h.Reason = dbreplica.ReasonContainersOff
		lost = append(lost, h)
	}
	return lost, taking, unread, nil
}

// describeLost says what there is of each database before anything is decided,
// counts what its folder has, and answers the copies that stay, by folder and
// data.
func describeLost(dataDir string, lost, taking []HeldSite, out io.Writer) (map[string]bool, error) {
	copies := map[string]bool{}
	for i, h := range lost {
		if h.Folder == "" {
			fmt.Fprintf(out, "%s: %s: %s.\n", h.Site, h.why(), oneLine(h.Error))
			fmt.Fprintln(out, "  Repair the file first if you can, so that it names every database of the site: then the site is handed out if they were here when this node became the writer.")
			fmt.Fprintln(out, "  Otherwise each one starts with what its folder in the site's files has, or as a new, empty database.")
			continue
		}
		fmt.Fprintf(out, "%s: %s.\n", h.name(), h.why())
		has, err := inFolder(dataDir, h.Site, h.Folder)
		lost[i].Files, lost[i].Bytes = has.files, has.bytes
		switch {
		case err != nil:
			fmt.Fprintf(out, "  what the site's files have of it cannot all be read: %s\n", oneLine(err.Error()))
		case h.Reason == dbreplica.ReasonNoContainerSite:
			fmt.Fprintf(out, "  its folder in the site's files has %s%s.\n", has.count(), lastWritten(has.written))
		case has.files == 0:
			fmt.Fprintln(out, "  the site's files have nothing of it: it starts as a new, empty database.")
		default:
			fmt.Fprintf(out, "  the site's files have %s of it%s: the project starts from them, whether they are complete or not.\n", has.count(), lastWritten(has.written))
		}
		beside, err := dbreplica.ListCopies(dataDir, h.Site, h.Folder)
		if err != nil {
			return nil, fmt.Errorf("the copies of %s on this node cannot be listed: %w; repair that on this node first", h.name(), err)
		}
		for _, data := range beside {
			copies[h.Folder+"/"+data] = true
			whole := "may be complete"
			if (h.Reason == dbreplica.ReasonContainersOff || h.Reason == dbreplica.ReasonNoContainerSite) && isReplica(dataDir, h, data) {
				whole = "is complete"
			}
			fmt.Fprintf(out, "  this node has a copy of it that the site's files do not have: %s, %s. It %s, and is kept for %s.\n", data, copyText(dataDir, h.Site, h.Folder, data), whole, keptFor())
		}
	}
	for _, h := range taking {
		fmt.Fprintf(out, "%s stays as it is: %s.\n", h.name(), h.Reason.Text())
	}
	kept, err := dbreplica.ListKept(dataDir, lost[0].Site)
	if err != nil {
		fmt.Fprintf(out, "warning: the copies on this node that are out of use cannot all be listed: %s\n", oneLine(err.Error()))
	}
	if len(kept) > 0 {
		fmt.Fprintln(out, "copies on this node that are out of use:")
		for _, k := range kept {
			fmt.Fprintf(out, "  %s\n", describeKept(dataDir, lost[0].Site, k))
		}
	}
	return copies, nil
}

// isReplica reports whether data is what the record of the database names.
func isReplica(dataDir string, h HeldSite, data string) bool {
	r, ok, err := dbreplica.Load(dataDir, h.Site, h.Folder)
	return err == nil && ok && r.Data == data
}

// sayKept names the copies that have just gone out of use as they are called
// now.
func sayKept(dataDir, site string, copies map[string]bool, out io.Writer) {
	if len(copies) == 0 {
		return
	}
	kept, err := dbreplica.ListKept(dataDir, site)
	for _, k := range kept {
		if copies[k.Folder+"/"+k.Data()] {
			fmt.Fprintf(out, "kept: %s/%s, for %s; `sitebin cluster replica forget %s %s/%s` deletes it now\n", k.Folder, k.Name, keptFor(), site, k.Folder, k.Name)
		}
	}
	if err != nil {
		fmt.Fprintf(out, "warning: the copies on this node that are out of use cannot all be listed: %s\n", oneLine(err.Error()))
	}
}

// forgetSteps are what forgetting one database takes, in order. After a cut the
// site is held back as before, and the command does all of them again, or
// nothing that is left to do matters:
//
//  1. The empty file that keeps the folder's place goes first. Once the note of
//     step 3 is there, nothing would look for it any more, and no project
//     starts with it.
//  2. The copies beside the record stay, as copies out of use that wait for a
//     decision: nobody knows what is in them. Without a record, the note of the
//     next step ends the hold, and a copy without a word of why it is there
//     would be taken for a leftover.
//  3. The note that the database may start here with what its folder has.
//  4. The record goes last. Until then it holds the site back.
//  5. The running node may have kept the place again, for the record. Without one
//     nobody does, and a static site would go out with the empty file.
//
// When not even the databases are known, the note is for all of them.
func forgetSteps(dataDir string, h HeldSite, now time.Time) []func() error {
	if h.Folder == "" {
		return []func() error{
			func() error { return dbreplica.SetSiteStarted(dataDir, h.Site) },
			func() error { return dbreplica.DropNotHereSite(dataDir, h.Site) },
		}
	}
	return []func() error{
		func() error { return releaseFolder(dataDir, h.Site, h.Folder) },
		func() error { return keepCopies(dataDir, h, now) },
		func() error { return dbreplica.SetStarted(dataDir, h.Site, h.Folder) },
		func() error { return dbreplica.RemoveRecord(dataDir, h.Site, h.Folder) },
		func() error { return releaseFolder(dataDir, h.Site, h.Folder) },
		func() error { return dbreplica.DropNotHere(dataDir, h.Site, h.Folder) },
	}
}

// releaseFolder removes the empty file that keeps the place of a database's
// folder in a site's files, durably, and nothing else.
func releaseFolder(dataDir, site, folder string) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	files := "sites/" + site + "/files"
	fi, err := root.Lstat(files + "/" + folder)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !fi.Mode().IsRegular() || fi.Size() != 0 {
		return nil
	}
	if err := root.Remove(files + "/" + folder); err != nil {
		return err
	}
	return syncDir(filepath.Join(dataDir, filepath.FromSlash(files)))
}

// keepCopies puts every copy beside the record of a database out of use, to
// wait for a decision.
func keepCopies(dataDir string, h HeldSite, now time.Time) error {
	copies, err := dbreplica.ListCopies(dataDir, h.Site, h.Folder)
	if err != nil {
		return err
	}
	rec, known, err := dbreplica.Load(dataDir, h.Site, h.Folder)
	if err != nil {
		rec, known = dbreplica.Record{}, false // it cannot be read, which is why the site is held back
	}
	for _, data := range copies {
		k := dbreplica.Kept{Why: h.Reason, Waits: true, Since: now}
		if known && data != rec.Data {
			k.Why = dbreplica.ReasonUnfinished
		}
		if data == rec.Old {
			k.Why = whyReplaced(rec)
			if !rec.OldSince.IsZero() {
				k.Since = rec.OldSince
			}
		}
		if err := dbreplica.Keep(dataDir, h.Site, h.Folder, data, k.Noted(now)); err != nil {
			return err
		}
	}
	return nil
}

// content is what a folder has: the files that are not empty, and when the newest
// of them was last written, which tells a person which of two copies is the newer
// one.
type content struct {
	files   int
	bytes   int64
	written time.Time
}

func (c content) count() string {
	files := "1 file"
	if c.files != 1 {
		files = fmt.Sprintf("%d files", c.files)
	}
	return files + ", " + store.HumanBytes(c.bytes)
}

// lastWritten goes on after a size.
func lastWritten(at time.Time) string {
	if at.IsZero() {
		return ""
	}
	return ", last written " + stampOrNever(at)
}

// inFolder is what a database's folder in the site's files has.
func inFolder(dataDir, site, folder string) (content, error) {
	return contentOf(dataDir, "sites/"+site+"/files/"+folder)
}

// contentOf is what the folder rel below dataDir has, nothing when it is missing.
// What a server removes meanwhile does not count.
func contentOf(dataDir, rel string) (c content, err error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return c, err
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), rel, func(_ string, e fs.DirEntry, err error) error {
		if err == nil && e.Type().IsRegular() {
			var fi fs.FileInfo
			if fi, err = e.Info(); err == nil && fi.Size() > 0 {
				c.files, c.bytes = c.files+1, c.bytes+fi.Size()
				if fi.ModTime().After(c.written) {
					c.written = fi.ModTime()
				}
			}
		}
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		return err
	})
	return c, err
}

// heldCopies are the copies beside the folder of a database that have anything in
// them, or that cannot be counted.
func heldCopies(dataDir string, h HeldSite) (out []HeldCopy) {
	names, _ := dbreplica.ListCopies(dataDir, h.Site, h.Folder) // forget says that it cannot
	for _, name := range names {
		if c, err := contentOf(dataDir, dbreplica.DataPath(h.Site, h.Folder, name)); err != nil || c.files > 0 {
			out = append(out, HeldCopy{Name: name, Bytes: c.bytes, Written: c.written})
		}
	}
	return out
}

// findCopy is the kept copy of this name; folder may be "". With cut it is also one
// that somebody said yes to delete and whose removal was not finished: again is
// true then.
func findCopy(dataDir, site, folder, name string, cut bool) (k dbreplica.Kept, again bool, err error) {
	wanted := func(list []dbreplica.Kept) (found []dbreplica.Kept, names []string) {
		for _, k := range list {
			names = append(names, k.Folder+"/"+k.Name)
			if k.Name == name && (folder == "" || k.Folder == folder) {
				found = append(found, k)
			}
		}
		return found, names
	}
	kept, lerr := dbreplica.ListKept(dataDir, site)
	found, names := wanted(kept)
	if len(found) == 0 && cut {
		removals, err := dbreplica.ListCutRemovals(dataDir, site)
		if rest, all := wanted(removals); len(rest) > 0 {
			found, names, again = rest, all, true
		}
		lerr = cmp.Or(lerr, err)
	}
	switch {
	case len(found) > 1:
		return k, false, fmt.Errorf("site %s has several copies of that name: name one as %s", site, strings.Join(names, " or "))
	case len(found) == 0 && lerr != nil:
		return k, false, fmt.Errorf("the copies of site %s cannot be listed: %w", site, lerr)
	case len(found) == 0 && len(kept) == 0:
		return k, false, fmt.Errorf("this node has no copy of a database of site %s that is out of use", site)
	case len(found) == 0:
		return k, false, fmt.Errorf("this node has no copy %s of site %s; it has %s", name, site, strings.Join(names, ", "))
	}
	return found[0], again, nil
}

// forgetCopy removes one copy that is out of use; folder may be "".
func forgetCopy(dataDir, site, folder, name string, force bool, env ext.CommandEnv, out io.Writer) error {
	k, asked, err := findCopy(dataDir, site, folder, name, true)
	if err != nil {
		return err
	}
	refuse := func() error {
		return cmp.Or(refuseLockedSite(dataDir, site, false, force), refuseWanted(dataDir, site, k.Folder))
	}
	if err := refuse(); err != nil {
		return err
	}
	if !asked {
		fmt.Fprintf(out, "%s\n", describeKept(dataDir, site, k))
		fmt.Fprintln(out, "It is deleted for good. It may hold data that no other copy of this database has.")
		if err := askYes(env.Stdin, out, "delete it"); err != nil {
			return err
		}
		if err := refuse(); err != nil {
			return err
		}
	}
	if err := dbreplica.RemoveKept(dataDir, site, k.Folder, k.Name); err != nil {
		return fmt.Errorf("the copy could not be removed completely: %w; run the command again", err)
	}
	fmt.Fprintf(out, "%s/%s of site %s is deleted.\n", k.Folder, k.Name, site)
	return nil
}

// refuseWanted refuses while somebody asked for a start from one of the
// folder's kept copies.
func refuseWanted(dataDir, site, folder string) error {
	wanted, err := dbreplica.UseAsked(dataDir, site, folder)
	if err != nil {
		return err
	}
	if wanted {
		return fmt.Errorf("the database %s/%s is about to start from one of its copies: wait until it runs", site, folder)
	}
	return nil
}

// refuseLockedSite refuses for a site that is locked, or of which that cannot
// be told, unless force: it is evidence. With must a site that is not here is
// refused, too.
func refuseLockedSite(dataDir, site string, must, force bool) error {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return err
	}
	defer root.Close()
	m, ok, err := siteMeta(root, site)
	switch {
	case err == nil && !ok && must:
		return fmt.Errorf("this node has no site %s", site)
	case force:
		return nil
	case err != nil:
		return fmt.Errorf("whether site %s is locked cannot be told: %w; --force goes on all the same", site, err)
	case m.Locked != nil && m.Locked.Hold != nil:
		return fmt.Errorf("site %s is locked, and an evidence hold is on it; --force goes on all the same", site)
	case m.Locked != nil:
		return fmt.Errorf("site %s is locked, and its data may be evidence; --force goes on all the same", site)
	}
	return nil
}

// copyText is how large a copy in use is, and when it was last written.
func copyText(dataDir, site, folder, name string) string {
	c, err := contentOf(dataDir, dbreplica.DataPath(site, folder, name))
	if err != nil {
		return "its size cannot be told"
	}
	return store.HumanBytes(c.bytes) + lastWritten(c.written)
}

// copySize is how large a copy is, for people.
func copySize(dataDir, site, folder, name string) string {
	n, err := dbreplica.CopySize(dataDir, site, folder, name)
	if err != nil {
		return "its size cannot be told"
	}
	return store.HumanBytes(n)
}

// keptFor is how long a copy waits for a decision.
func keptFor() string { return plural(int64(dbreplica.KeepForDecision/(24*time.Hour)), "day") }

// describeKept is a kept copy in one line.
func describeKept(dataDir, site string, k dbreplica.Kept) string {
	s := fmt.Sprintf("%s/%s: %s", k.Folder, k.Name, copySize(dataDir, site, k.Folder, k.Name))
	if !k.Since.IsZero() {
		s += ", out of use since " + stampOrNever(k.Since)
	}
	if k.Why != "" {
		s += ", because " + k.Why.Text()
	}
	if what := dbreplica.LacksText(k.Lacks); what != "" {
		s += "; it " + what
	}
	return oneLine(s + "; " + keptCopyOf(site, k).fate(time.Now()))
}

// askYes goes on only after the answer yes.
func askYes(in io.Reader, out io.Writer, what string) error {
	fmt.Fprintf(out, "type yes to %s: ", what)
	if strings.TrimSpace(readLine(in)) != "yes" {
		return errors.New("not confirmed: nothing changed")
	}
	return nil
}
