//go:build ee

package cluster

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The sites a writer holds back from its followers.
//
// A follower deletes what the writer does not have. A node that has just become
// the writer may lack a site's database: it had a replica of it, which still has
// to be moved into the site's files, or nothing at all. Another node may have
// the last complete copy, and would delete it. So the writer hands out no files
// of such a site (repl.Writer.SetSiteReady) until every database is complete in
// them. What decides lies on the disk and is read at each request, so it is
// right after a crash as well:
//
//   - a record that says so (dbreplica.Held). It goes last, when the database is
//     in its place;
//   - without one, a database that has run (meta.json has it) and has nothing in
//     its folder here, unless it was started here since this node became the
//     writer. Then the owner emptied it;
//   - the note of a node that an emergency made the writer (dbreplica.Checked),
//     for the sites whose databases it did not know then: such a site waits until
//     its services name a database, and each that they name was here.
//
// The second is read from what the site's owner, and a start that fails, can
// change, and it is just as true of a database that is only being made. So a node
// that an emergency made the writer turns it into the first, once, before it
// answers anybody (noteMissing). Every other writer lacks nothing but what its
// records say. What is found later only holds the site back while it lasts.
//
// The other nodes keep their copies meanwhile, but a planned switchover waits and
// the site has no second copy of what is written now. So the node itself, and
// not whoever runs the containers, says so: in its log, in `sitebin cluster
// status` and to whoever asks HeldSites.

const (
	// heldEvery is how often a writer goes over the sites it holds back, and any
	// node over the ones it does not know.
	heldEvery = time.Minute
	// heldLogEvery is how often the log names one that is still held back.
	heldLogEvery = time.Hour
	// maxSiteMeta bounds the meta.json this file reads.
	maxSiteMeta = 16 << 20
)

// ComposeServices reads the services of a compose file, with their names, images
// and volumes as meta.json has them (containers.ComposeServices; this package
// does not import the one that knows the file). A file it refuses is an error.
type ComposeServices func(compose []byte) ([]store.ContainerService, error)

// HeldSite is a database folder of a site this writer holds back.
type HeldSite struct {
	Site string `json:"site"`
	// Folder is the database's folder, "" when not even the names of the
	// folders are known.
	Folder string           `json:"folder,omitempty"`
	Reason dbreplica.Reason `json:"reason"`
	// Error is what is wrong when something cannot be read.
	Error string `json:"error,omitempty"`
	// Since is when it began, as far as the disk says so: not when this
	// process found it.
	Since time.Time `json:"since,omitzero"`

	// NeedsForget says that only `sitebin cluster replica forget` ends it: this
	// node cannot tell whether files that somebody put back are the whole
	// database.
	NeedsForget bool `json:"needs_forget,omitempty"`
	// Files and Bytes are what the folder has here, and Written is when the newest
	// of its files was last written. Copies are what else this node has of the
	// database, beside the folder. Status finds them out; HeldSites does not.
	Files   int        `json:"files,omitempty"`
	Bytes   int64      `json:"bytes,omitempty"`
	Written time.Time  `json:"written,omitzero"`
	Copies  []HeldCopy `json:"copies,omitempty"`

	// service runs the database, when nothing of it is here and no record says
	// so.
	service string
	// missed says that the folder was not here at the look of a new writer
	// (dbreplica.Checked), and no record says so.
	missed bool
}

// HeldCopy is a copy of a database that the site's files do not have.
type HeldCopy struct {
	Name    string    `json:"name"`
	Bytes   int64     `json:"bytes,omitempty"`
	Written time.Time `json:"written,omitzero"`
}

// noCopy reports whether nothing brings the database into the site's files by
// itself: a record that cannot be read says no more.
func (h HeldSite) noCopy() bool {
	switch h.Reason {
	case dbreplica.ReasonNoCopy, dbreplica.ReasonUnreadable, dbreplica.ReasonOlderVersion, dbreplica.ReasonInterrupted:
		return h.Folder != ""
	}
	return false
}

// why is what is wrong, in words.
func (h HeldSite) why() string {
	if h.missed {
		return "it was not found in the site's files when this node became the writer"
	}
	return h.Reason.Text()
}

// name is what a line of the status calls it.
func (h HeldSite) name() string {
	if h.Folder == "" {
		return h.Site
	}
	return h.Site + "/" + h.Folder
}

// heldBook is what a writer remembers of the sites it holds back.
type heldBook struct {
	mu     sync.Mutex
	list   []HeldSite
	found  map[heldKey]time.Time // when this process first saw it
	logged map[heldKey]heldLine
}

type heldKey struct{ site, folder string }

type heldLine struct {
	at     time.Time
	reason dbreplica.Reason
}

// siteReady answers repl.Writer.SetSiteReady: whether every database of the
// site is complete in its files here. A site without a database is ready. After
// an error nobody knows, which holds the site back, too.
func (n *Node) siteReady(site string) (bool, error) {
	if err := n.DatabasesKnown(site); err != nil {
		return false, err
	}
	held, err := heldFolders(n.dir, site, n.o.ComposeServices)
	return err == nil && len(held) == 0, err
}

// holdReader reads from a data folder what holds its sites back.
type holdReader struct {
	root    *os.Root
	dataDir string
	read    ComposeServices
	// open is Checked.Open of a node that an emergency made the writer; unread
	// is why it cannot be told.
	open   map[string][]string
	unread error
	// looking is noteMissing's: it wants to know of every site whose databases
	// are not known. Every other writer had them all along, so that a compose
	// file somebody just broke says nothing.
	looking bool
}

func openHolds(dataDir string, read ComposeServices) (*holdReader, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	c, _, err := dbreplica.LoadChecked(dataDir)
	return &holdReader{root: root, dataDir: dataDir, read: read, open: c.Open, unread: err}, nil
}

func (r *holdReader) close() { r.root.Close() }

// heldFolders are the database folders of a site that are not complete here,
// sorted. After an error they are the ones that are known all the same; there
// may be more.
func heldFolders(dataDir, site string, read ComposeServices) ([]HeldSite, error) {
	r, err := openHolds(dataDir, read)
	if err != nil {
		return nil, err
	}
	defer r.close()
	m, _, merr := siteMeta(r.root, site)
	held, err := r.held(site, m)
	return held, cmp.Or(merr, err)
}

// held is heldFolders of a site with m as its meta.json. Of an empty m only the
// records can be told.
func (r *holdReader) held(site string, m store.Meta) ([]HeldSite, error) {
	if m.Deleting() {
		return nil, nil // deleted: nobody is to keep anything of it
	}
	recorded, err := dbreplica.Held(r.dataDir, site)
	if err != nil {
		return nil, err
	}
	held := make([]HeldSite, 0, len(recorded))
	for _, h := range recorded {
		if h.Reason == dbreplica.ReasonTakingOver && m.ID != "" && m.Mode != store.ModeContainer {
			h.Reason = dbreplica.ReasonNoContainerSite // nothing takes it over
		}
		held = append(held, HeldSite{Site: site, Folder: h.Folder, Reason: h.Reason, Since: h.Since, NeedsForget: h.Reason != dbreplica.ReasonTakingOver})
	}
	left, err := r.leftOut(site, m)
	if err != nil {
		return held, err
	}
	held = append(held, left...)
	missing, err := r.missing(site, m)
	for _, h := range missing {
		if !slices.ContainsFunc(held, func(o HeldSite) bool { return o.Folder == h.Folder }) {
			held = append(held, h)
		}
	}
	slices.SortFunc(held, func(a, b HeldSite) int { return cmp.Compare(a.Folder, b.Folder) })
	return held, err
}

// leftOut are the databases whose records call the files complete and name a copy
// that they replaced, while there are no files. Such a site was a static one when
// that was noted, or its files went since: which copy it is to have is for an
// operator to say, also when nothing else says that it ever ran a database.
func (r *holdReader) leftOut(site string, m store.Meta) (held []HeldSite, err error) {
	if m.Mode != store.ModeContainer {
		return nil, nil
	}
	// One that cannot be read holds the site already.
	for _, rec := range dbreplica.ListSite(r.dataDir, site).Records {
		if rec.Use != dbreplica.UseFiles || !rec.Files || rec.Old == "" {
			continue
		}
		if started, err := startedHere(r.dataDir, site, rec.Folder); err != nil {
			return held, err
		} else if started {
			continue
		}
		nothing, _, err := nothingIn(r.root, site, rec.Folder)
		if err != nil {
			return held, err
		}
		if nothing {
			held = append(held, HeldSite{Site: site, Folder: rec.Folder, Reason: dbreplica.NoCopyHere(rec.Reason), Since: rec.Since, NeedsForget: true, service: rec.Service})
		}
	}
	return held, nil
}

// missing are the databases of a site that have run and of which nothing is here,
// whatever a record says: that the files are complete is not so when there are
// none. Of a site in open, they are also the ones that were not here at the look,
// whatever has come since.
func (r *holdReader) missing(site string, m store.Meta) ([]HeldSite, error) {
	if m.Mode != store.ModeContainer || m.Container == nil || m.Container.AppliedAt == nil {
		return nil, nil
	}
	if started, err := dbreplica.SiteStarted(r.dataDir, site); err != nil || started {
		return nil, err
	}
	here, open := r.open[site]
	services := m.Container.Services
	if len(services) == 0 {
		// It has run, and what has run is not known: an older version emptied the
		// list when a start failed. That is no word of a site without a database.
		var unknown *HeldSite
		var err error
		if services, unknown, err = composeServices(r.root, site, r.read); err != nil {
			return nil, err
		} else if unknown != nil {
			if r.unread != nil {
				unknown.Error += "; " + oneLine(r.unread.Error())
			} else if !open && !r.looking {
				return nil, nil
			}
			return []HeldSite{*unknown}, nil
		}
	}
	var out []HeldSite
	named := false
	for _, s := range services {
		folder, ok := dbreplica.DataFolder(s.Image, s.Volumes)
		if !ok || slices.ContainsFunc(out, func(h HeldSite) bool { return h.Folder == folder }) {
			continue
		}
		named = true
		if started, err := dbreplica.Started(r.dataDir, site, folder); err != nil {
			return out, err
		} else if started {
			continue
		}
		h := HeldSite{Site: site, Folder: folder, Reason: dbreplica.ReasonNoCopy, service: s.Name}
		if open && !slices.Contains(here, folder) {
			h.missed, h.NeedsForget = true, true
			out = append(out, h)
			continue
		}
		empty, since, err := nothingIn(r.root, site, folder)
		if err != nil {
			return out, err
		}
		if empty {
			if h.Since = since; open {
				h.service = "" // it was here, so that is no word of a lost one
			}
			out = append(out, h)
		}
	}
	if open && !named {
		return []HeldSite{{Site: site, Reason: dbreplica.ReasonUnknown,
			Error: "its services name no database, and they were not known when this node became the writer"}}, nil
	}
	return out, nil
}

// here are the root folders of a site's files that have something in them, and
// those of which a record speaks, which holds the site itself for as long as it
// must. None when they cannot be listed.
func (r *holdReader) here(site string) []string {
	out := []string{}
	if held, err := dbreplica.Held(r.dataDir, site); err == nil {
		for _, h := range held {
			out = append(out, h.Folder)
		}
	}
	d, err := r.root.Open("sites/" + site + "/files")
	if err != nil {
		return out
	}
	defer d.Close()
	entries, _ := d.ReadDir(-1)
	for _, e := range entries {
		if !e.IsDir() || !dbreplica.ValidFolder(e.Name()) || slices.Contains(out, e.Name()) {
			continue
		}
		if nothing, _, err := nothingIn(r.root, site, e.Name()); err == nil && !nothing {
			out = append(out, e.Name())
		}
	}
	slices.Sort(out)
	return out
}

// composeServices are the services of the site's compose file. When it does not
// tell them, unknown says what is wrong with the file.
func composeServices(root *os.Root, site string, read ComposeServices) (services []store.ContainerService, unknown *HeldSite, err error) {
	files := "sites/" + site + "/files"
	cannot := func(why string, since time.Time) ([]store.ContainerService, *HeldSite, error) {
		return nil, &HeldSite{Site: site, Reason: dbreplica.ReasonUnknown, Error: why, Since: since}, nil
	}
	f, fi, err := fsx.OpenRegular(root, files+"/"+store.ComposeFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		var since time.Time
		if dir, err := root.Lstat(files); err == nil {
			since = dir.ModTime()
		}
		return cannot(store.ComposeFile+" is missing", since)
	case errors.Is(err, fsx.ErrNotRegular):
		return cannot(store.ComposeFile+" is not a regular file", time.Time{})
	case err != nil:
		return nil, nil, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, store.MaxComposeBytes+1))
	switch {
	case err != nil:
		return nil, nil, err
	case len(b) > store.MaxComposeBytes:
		return cannot(store.ComposeFile+" is too large", fi.ModTime())
	case read == nil:
		return cannot("nothing here reads "+store.ComposeFile, fi.ModTime())
	}
	if services, err = read(b); err != nil {
		why := oneLine(err.Error())
		if !strings.HasPrefix(why, store.ComposeFile) {
			why = store.ComposeFile + ": " + why
		}
		return cannot(why, fi.ModTime())
	}
	return services, nil, nil
}

// errAFile ends nothingIn's walk.
var errAFile = errors.New("a file that is not empty")

// nothingIn reports whether a root folder of a site's files has no file that is
// not empty: it is missing, or has folders only, or is itself an empty file,
// which keeps its place so that no version of Sitebin makes a new database
// there. since is when that was last changed.
func nothingIn(root *os.Root, site, folder string) (nothing bool, since time.Time, err error) {
	files := "sites/" + site + "/files"
	fi, err := root.Lstat(files + "/" + folder)
	if errors.Is(err, fs.ErrNotExist) {
		if fi, err = root.Lstat(files); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return false, time.Time{}, err
		} else if err == nil {
			since = fi.ModTime()
		}
		return true, since, nil
	}
	if err != nil {
		return false, time.Time{}, err
	}
	if !fi.IsDir() {
		return fi.Mode().IsRegular() && fi.Size() == 0, fi.ModTime(), nil
	}
	err = fsx.Walk(root, files+"/"+folder, func(_ string, fi fs.FileInfo, _ func() (string, error)) error {
		if fi.Mode().IsRegular() && fi.Size() > 0 {
			return errAFile
		}
		return nil
	})
	if errors.Is(err, errAFile) {
		return false, fi.ModTime(), nil
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return false, time.Time{}, err
	}
	return true, fi.ModTime(), nil
}

// siteMeta reads a site's meta.json; false when there is no such site.
func siteMeta(root *os.Root, site string) (store.Meta, bool, error) {
	f, _, err := fsx.OpenRegular(root, "sites/"+site+"/meta.json")
	if errors.Is(err, fs.ErrNotExist) {
		return store.Meta{}, false, nil
	}
	if err != nil {
		return store.Meta{}, false, err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxSiteMeta+1))
	if err != nil {
		return store.Meta{}, false, err
	}
	if len(b) > maxSiteMeta {
		return store.Meta{}, false, fmt.Errorf("cluster: sites/%s/meta.json is larger than %d bytes", site, maxSiteMeta)
	}
	m, err := store.DecodeMeta(b)
	if err != nil {
		return store.Meta{}, false, fmt.Errorf("cluster: sites/%s/meta.json: %w", site, err)
	}
	return m, true, nil
}

// listHeld lists the folders for which a writer holds a site below dataDir back,
// by site and folder. containersOff says that this node runs none, so that no
// replica is taken over; begun is when the node became the writer: before that,
// it held nothing back. An error says that the sites could not be listed.
func listHeld(dataDir string, read ComposeServices, containersOff bool, begun, now time.Time) ([]HeldSite, error) {
	r, err := openHolds(dataDir, read)
	if err != nil {
		return nil, err
	}
	defer r.close()
	list, err := r.all()
	if err != nil {
		return nil, err
	}
	for i := range list {
		h := &list[i]
		if containersOff && h.Reason == dbreplica.ReasonTakingOver {
			h.Reason = dbreplica.ReasonContainersOff
		}
		if h.Reason != dbreplica.ReasonUnreadable || h.Folder != "" { // of a site nobody can read, nothing says since when
			if h.Since.Before(begun) {
				h.Since = begun
			}
			if h.Since.After(now) { // from a clock that was wrong
				h.Since = time.Time{}
			}
		}
	}
	return list, nil
}

// all goes over all sites and lists the folders that are not complete here, or
// not known to be, by site and folder. While the sites are missing
// (store.CheckSites) it is that error: an empty list would say that nothing is
// held, and nothing lacks.
func (r *holdReader) all() ([]HeldSite, error) {
	if err := store.CheckSites(r.dataDir); err != nil {
		return nil, err
	}
	out, err := r.list()
	if err == nil {
		err = store.CheckSites(r.dataDir) // they may have gone meanwhile
	}
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (r *holdReader) list() ([]HeldSite, error) {
	d, err := r.root.Open("sites")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	var out []HeldSite
	for _, site := range names {
		if !dbreplica.ValidSite(site) {
			continue
		}
		m, ok, merr := siteMeta(r.root, site)
		if merr == nil && (!ok || m.Mode != store.ModeContainer && m.Container == nil) {
			continue // it never had a container
		}
		held, err := r.held(site, m)
		if err = cmp.Or(merr, err); err != nil {
			// siteReady answers with the same error, so the site is held back.
			out = append(out, HeldSite{Site: site, Reason: dbreplica.ReasonUnreadable, Error: oneLine(err.Error())})
		}
		out = append(out, held...)
	}
	return out, nil
}

// noteMissing looks for the databases that this node lacks, which an emergency
// has just made the writer: a promotion, which does not wait until the node has
// everything, or a backup that was put back. The look comes before the node
// answers anybody and before a project starts, and it is not done again: from
// then on, a folder with nothing in it may belong to a database that is only being
// made, or put back, and a record would hold its site back for good. What it
// could not tell, or not note down, the next start looks at again, by what the
// first look saw.
//
// An error keeps the node from starting: only now can it be told what is missing.
// A node that is known to have been up in this epoch gets none.
func (n *Node) noteMissing(st State) error {
	log := n.o.Logger
	begun, ok := tookOver(st, n.id.NodeID)
	if !ok || begun.Kind != KindPromote && begun.Kind != KindRestore {
		return nil
	}
	last, was, err := dbreplica.LoadChecked(n.dir)
	if err != nil {
		log.Error("cluster: whether this node has looked for the databases it lacks cannot be told; it looks again", "error", err)
	}
	was = was && last.Epoch == begun.Epoch
	up := was // in this epoch
	switch {
	case was && len(last.Open) == 0:
		return nil
	case !was && begun.Kind == KindPromote:
		var pm promotedMarker
		if fresh, merr := readMarker(n.dir, PromotedFile, &pm); merr != nil {
			log.Error("cluster: whether the promotion is a new one cannot be told; this node looks for the databases it lacks", "error", merr)
		} else if up = !fresh || pm.Epoch != begun.Epoch; up && err == nil {
			return nil // a version that did not look has long run the projects
		}
	}
	cannot := func(what string, err error) error {
		err = fmt.Errorf("cluster: %s: %w", what, err)
		if up {
			log.Error(err.Error() + "; what an earlier start noted down still holds")
			return nil
		}
		return fmt.Errorf("%w; it does not start. Repair that on this node, or stop it and run `sitebin cluster promote --accept-loss` on another node. "+
			"The others go on serving what they have for SITEBIN_CLUSTER_STALE_AFTER (%s by default) after the last answer of a writer", err, shortDuration(DefaultStaleAfter))
	}
	r, err := openHolds(n.dir, n.o.ComposeServices)
	if err != nil {
		return cannot("which databases this node lacks cannot be told", err)
	}
	defer r.close()
	r.looking, r.open = true, nil
	if was {
		r.open = last.Open
	}
	list, err := r.all()
	if err != nil {
		return cannot("which databases this node lacks cannot be told", err)
	}
	if was {
		list = slices.DeleteFunc(list, func(h HeldSite) bool { _, open := last.Open[h.Site]; return !open })
	}
	undecided, err := recordMissing(n.dir, list, n.o.Now())
	if err != nil {
		log.Error("cluster: a database that is not on this node could not be noted down", "error", err)
	}
	open := map[string][]string{}
	for _, site := range undecided {
		if here, was := r.open[site]; was {
			open[site] = here
		} else {
			open[site] = r.here(site)
		}
	}
	if was && maps.EqualFunc(open, last.Open, slices.Equal) {
		return nil
	}
	if err := dbreplica.SaveChecked(n.dir, dbreplica.Checked{Epoch: begun.Epoch, Open: open}); err != nil {
		return cannot("that this node has looked for the databases it lacks cannot be noted down", err)
	}
	return nil
}

// recordMissing gives each missing database of list a record that says so. From
// then on the record holds the site, whatever becomes of the site's meta.json,
// its compose file and the folder. undecided are the sites of which that could not
// be told, or not be written.
func recordMissing(dataDir string, list []HeldSite, now time.Time) (undecided []string, err error) {
	var errs []error
	waits := dumpsWaiting(dataDir)
	for _, h := range list {
		if h.Reason == dbreplica.ReasonUnknown || h.Reason == dbreplica.ReasonUnreadable {
			undecided = append(undecided, h.Site)
			continue
		}
		if h.service == "" {
			continue // its record says it already, or it was here
		}
		if slices.Contains(waits[h.Site], h.service) {
			continue // the project's next start makes the database from that
		}
		if err := recordNoCopy(dataDir, h, now); err != nil {
			undecided, errs = append(undecided, h.Site), append(errs, err)
		}
	}
	slices.Sort(undecided)
	return slices.Compact(undecided), errors.Join(errs...)
}

// dumpsWaiting are the services, by site, whose databases a dump of a backup that
// was put back still waits for. Of a site that cannot be told, none does.
func dumpsWaiting(dataDir string) map[string][]string {
	list, _ := store.WaitingRestores(dataDir)
	out := map[string][]string{}
	for _, w := range list {
		out[w.Site] = w.Services
	}
	return out
}

func recordNoCopy(dataDir string, h HeldSite, now time.Time) error {
	defer dbreplica.LockCopies(h.Site)()
	r, ok, err := dbreplica.Load(dataDir, h.Site, h.Folder)
	if err != nil {
		return err
	}
	if !ok {
		r = dbreplica.Record{Folder: h.Folder, Service: h.service}
	}
	if r.Since = h.Since; r.Since.IsZero() || r.Since.After(now) {
		r.Since = now
	}
	r.Files, r.State, r.Reason = false, dbreplica.None, dbreplica.ReasonNoCopy
	if _, err := dbreplica.Save(dataDir, h.Site, r); err != nil {
		return err
	}
	// `sitebin cluster replica forget` runs in a process of its own. It notes
	// that the database may start, and then removes the record: one of the two
	// sees what the other did.
	if started, err := startedHere(dataDir, h.Site, h.Folder); err != nil || !started {
		return err
	}
	return dbreplica.RemoveRecord(dataDir, h.Site, h.Folder)
}

// startedHere reports whether the database was started here since this node
// became the writer, or may be by an operator's word.
func startedHere(dataDir, site, folder string) (bool, error) {
	if started, err := dbreplica.SiteStarted(dataDir, site); err != nil || started {
		return started, err
	}
	return dbreplica.Started(dataDir, site, folder)
}

// writerSince is when the node became the writer for the last time: when the
// first of the epochs began that it has held without a break. Zero when the
// history does not say.
func writerSince(st State, node string) time.Time {
	var since time.Time
	for _, e := range slices.Backward(st.History) {
		if e.Writer != node {
			break
		}
		since = e.At
	}
	return since
}

// tookOver is the last epoch that began with other databases on the node than it
// had as the writer before: it became the writer, or a backup was put back. A
// resume is none.
func tookOver(st State, node string) (EpochEntry, bool) {
	for _, e := range slices.Backward(st.History) {
		if e.Writer != node {
			break
		}
		if e.Kind != KindResume {
			return e, true
		}
	}
	return EpochEntry{}, false
}

// HeldSites lists the database folders for which this writer holds a site back
// from its followers, as its last round found them; nothing on a follower.
func (n *Node) HeldSites() []HeldSite {
	n.held.mu.Lock()
	defer n.held.mu.Unlock()
	return slices.Clone(n.held.list)
}

// SiteHeld reports whether this writer holds the site back from its followers
// now (ext.ClusterHolds).
func (n *Node) SiteHeld(site string) bool {
	return n.replWriter != nil && n.replWriter.HeldBack(site)
}

// MarkSiteReady says that every database of the site is complete in its files
// here now: the site's unit is marked in the journal, and the followers ask for
// it at once. Nothing on a follower.
func (n *Node) MarkSiteReady(site string) {
	if n.journal == nil {
		return
	}
	n.journal.Mark(store.SiteUnit(site), true)
	if n.held.forget(site) {
		n.o.Logger.Info("cluster: a site is no longer held back from the followers", "site", site)
	}
}

// forget drops the site from the book and reports whether it was in it.
func (b *heldBook) forget(site string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	was := false
	for k := range b.found {
		if k.site == site {
			was = true
			delete(b.found, k)
			delete(b.logged, k)
		}
	}
	b.list = slices.DeleteFunc(b.list, func(h HeldSite) bool { return h.Site == site })
	return was
}

// runHeld goes over the sites this writer holds back until ctx ends. The ones it
// does not know come first, so that a round finds them ready.
func (n *Node) runHeld(ctx context.Context) {
	t := time.NewTicker(n.heldPeriod())
	defer t.Stop()
	for {
		n.heldRound()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			n.settleAgain()
		}
	}
}

func (n *Node) heldPeriod() time.Duration {
	if n.o.testHeldEvery > 0 {
		return n.o.testHeldEvery
	}
	return heldEvery
}

// heldRound finds the sites that are held back now, names the new ones in the
// log, and again every heldLogEvery, and marks each that is ready since the last
// round: `sitebin cluster replica forget` runs in a process of its own and
// cannot do that.
func (n *Node) heldRound() {
	st := n.cur.Load()
	if n.follower || st == nil || !n.Writer() {
		return
	}
	begun, now := writerSince(*st, n.id.NodeID), n.o.Now()
	list, err := listHeld(n.dir, n.o.ComposeServices, n.o.ContainersOff, begun, now)
	if err != nil {
		n.o.Logger.Error("cluster: which sites are held back from the followers cannot be told", "error", err)
		return
	}
	for _, h := range n.unsettled() {
		if !slices.ContainsFunc(list, func(o HeldSite) bool { return o.Site == h.Site }) {
			list = append(list, h)
		}
	}
	for _, site := range n.noteHeld(list, now) {
		n.MarkSiteReady(site)
	}
}

// noteHeld makes list what HeldSites answers, logs what is due, and answers the
// sites that are ready since the round before; they stay in the book until
// MarkSiteReady.
func (n *Node) noteHeld(list []HeldSite, now time.Time) (ready []string) {
	b := &n.held
	b.mu.Lock()
	defer b.mu.Unlock()
	found, logged := map[heldKey]time.Time{}, map[heldKey]heldLine{}
	still := map[string]bool{}
	for i, h := range list {
		k := heldKey{h.Site, h.Folder}
		still[h.Site] = true
		if found[k] = b.found[k]; found[k].IsZero() {
			found[k] = now
		}
		if h.Since.IsZero() {
			list[i].Since = found[k]
		}
		line, was := b.logged[k]
		if !was || line.reason != h.Reason || now.Sub(line.at) >= heldLogEvery {
			line = heldLine{at: now, reason: h.Reason}
			more := []any{"site", h.Site, "folder", h.Folder, "reason", h.why(), "since", list[i].Since.UTC().Format(time.RFC3339)}
			if h.Error != "" {
				more = append(more, "error", h.Error)
			}
			n.o.Logger.Warn("cluster: a site is held back from the followers: its database is not known to be complete in its files on this node; `sitebin cluster status` says what ends it", more...)
		}
		logged[k] = line
	}
	for k, at := range b.found {
		if still[k.site] {
			continue
		}
		found[k] = at
		if !slices.Contains(ready, k.site) {
			ready = append(ready, k.site)
		}
	}
	slices.Sort(ready)
	b.list, b.found, b.logged = list, found, logged
	return ready
}

// SiteGone reports whether the site was deleted, as far as this node can know:
// it has no folder here, all the folders of sites can be read, and neither all of
// them are missing nor this one alone (store.CheckDeleted). A follower must also
// have everything the writer has: one that still copies has not been told that a
// site is gone. After an error, and after false, nothing that was the site's may
// be removed.
func (n *Node) SiteGone(site string) (bool, error) {
	if !dbreplica.ValidSite(site) {
		return false, fmt.Errorf("cluster: %q is not a site id", site)
	}
	missing, err := n.noSiteFolder(site)
	// A follower can ask the writer about a site when its own folder of all
	// sites says nothing.
	if empty := n.follower && errors.Is(err, errNoSites); !empty && (err != nil || !missing) {
		return false, err
	}
	if !n.follower {
		err := store.CheckDeleted(n.dir, site)
		return err == nil, err
	}
	if n.progress == nil {
		return false, nil
	}
	p := n.progress()
	if !p.Reconciled {
		return false, nil
	}
	for _, u := range p.Pending {
		if u.Unit == store.SiteUnit(site) {
			return false, nil
		}
	}
	// It may have come between the two looks.
	missing, err = n.noSiteFolder(site)
	empty := errors.Is(err, errNoSites)
	if !empty && (err != nil || !missing) {
		return false, err
	}
	// Whatever the writer says: what this node itself has lost was not deleted.
	if lost := store.CheckDeleted(n.dir, site); lost != nil {
		return false, lost
	}
	if empty {
		return n.writerHasNot(site, err)
	}
	return true, nil
}

// errNoSites says that the folder of all sites is empty while this node has
// copies of databases: the last site was deleted, or its disk is not there.
var errNoSites = errors.New("cluster: the folder of all sites is empty while this node has copies of databases; is its disk there?")

// writerHasNot reports whether the writer says in so many words that it does not
// have the site. Any other answer, and none, leaves it with unsure.
func (n *Node) writerHasNot(site string, unsure error) (bool, error) {
	ask := n.kept.ask
	if ask == nil {
		ask = n.askWriterLacks
	}
	ctx, cancel := context.WithTimeout(context.Background(), keptAskMax)
	defer cancel()
	if _, err := ask(ctx, site); errors.Is(err, errSiteUnknown) {
		return true, nil
	}
	return false, unsure
}

// noSiteFolder reports whether the folder of all sites is there and the site's
// is not.
func (n *Node) noSiteFolder(site string) (bool, error) {
	d, err := os.Open(abs(n.dir, "sites"))
	if err != nil {
		return false, err
	}
	names, err := d.Readdirnames(-1)
	d.Close()
	if err != nil {
		return false, err
	}
	if len(names) == 0 {
		// A volume that is not mounted looks like this, too.
		if kept, err := dbreplica.List(n.dir); len(kept) > 0 || err != nil {
			return false, cmp.Or(err, fmt.Errorf("%w If site %s was deleted, `sitebin cluster replica forget %s <copy>` deletes a copy of it", errNoSites, site, site))
		}
	}
	return !slices.Contains(names, site), nil
}
