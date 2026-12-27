//go:build ee

// Package dbreplica is what the two sides of a database replica agree on. A
// follower keeps a running replica of each MySQL database of the container
// projects; this package has its record on disk, its state as other nodes
// see it, and the settings, the account and the password both servers use.
//
// The rules that keep it honest:
//
//   - A record that cannot be read, or that says something this version does
//     not know, is an error and never "no replica". Whoever starts a database
//     or copies its files on that answer would do it on the wrong copy.
//   - A record is replaced as a whole: written beside, synced, renamed. A
//     crash leaves the old one or the new one.
//   - A record goes before the data it names, so that none calls a copy
//     usable that is half removed.
//   - Site ids and folder names are checked before they become a path.
//   - Nothing here makes cluster/node, so nothing is written for a node that
//     has left its cluster.
//   - The password is in the answers of Password and AccountSQL and in no
//     error, status or record.
//
// It imports only the standard library.
package dbreplica

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// State is how a database's replica is.
type State string

const (
	Replicating State = "replicating"
	Waiting     State = "waiting" // seeded, no connection or not checked yet
	Broken      State = "broken"  // seeded, cannot go on
	Seeding     State = "seeding"
	None        State = "none"
)

// states are all of them, the worst first.
var states = []State{Broken, Waiting, Seeding, None, Replicating}

// Use says which copy a promotion starts from.
type Use string

const (
	UseFiles   Use = ""
	UseReplica Use = "replica"
)

// MaxEventsOff is how many names Record.EventsOff takes.
const MaxEventsOff = 1000

// Record is what this node knows of one database: <Dir>/<site>/<folder>/state.json.
// It belongs to the folder, not to the service, so a renamed service keeps
// its replica.
type Record struct {
	Folder    string   `json:"folder"`               // under files/; also the record's own folder name
	Service   string   `json:"service"`              // the service that mounts it now
	Data      string   `json:"data,omitempty"`       // "d-<8 hex>", the seeded datadir; named only once its clone is complete
	Use       Use      `json:"use,omitempty"`        // which copy a promotion starts from
	Exclude   bool     `json:"exclude,omitempty"`    // leave Folder out of file replication
	Files     bool     `json:"files,omitempty"`      // a complete copy of Folder's files was applied and is kept up
	Mark      string   `json:"mark,omitempty"`       // UUID of this replica's marks, made with each seeding
	MarkNo    uint64   `json:"mark_no,omitempty"`    // the last one committed on the primary
	Log       uint64   `json:"log,omitempty"`        // number of the source's binary log at the last check
	Taking    uint64   `json:"taking,omitempty"`     // the epoch a take-over of this replica began in
	EventsOff []string `json:"events_off,omitempty"` // the primary's events that are switched off, each as EventName has it, at most MaxEventsOff
	// EventsUnknown says that nobody knows which events were switched off when
	// Data was in use, so a take-over switches none on.
	EventsUnknown bool      `json:"events_unknown,omitempty"`
	State         State     `json:"state"`
	Reason        Reason    `json:"reason,omitempty"`
	Source        string    `json:"source,omitempty"`   // server UUID the subset check last passed for
	Seeds         int       `json:"seeds,omitempty"`    // seedings in a row that made no replica that lasted; one that clones counts from the start
	Again         time.Time `json:"again,omitzero"`     // before this none begins; zero with Seeds > 0 when the last one was cut
	SeedsOf       string    `json:"seeds_of,omitempty"` // the project and the writer that Seeds and Again are about
	Since         time.Time `json:"since,omitzero"`
	LastSeen      time.Time `json:"last_seen,omitzero"` // when it last had everything the primary had
	Old           string    `json:"old,omitempty"`      // the data this record replaced, from the very write that did, until it is a kept copy or gone
	OldSince      time.Time `json:"old_since,omitzero"` // when that was
	// Lacks is what NoteNotApplied said of the database that this record takes the
	// place of, while nobody has read it: of Old, or without it of the one in the
	// site's folder.
	Lacks   string    `json:"lacks,omitempty"`
	Epoch   uint64    `json:"epoch,omitempty"`    // the epoch in which the primary last had all that the replica had applied and received
	Failed  bool      `json:"failed,omitempty"`   // a subset check failed since the one that Epoch is of
	Seeded  time.Time `json:"seeded,omitzero"`    // when Data was made; zero again once its loss was counted in Seeds
	LimitMB int       `json:"limit_mb,omitempty"` // the memory limit the kernel ended its server at
}

// eventRe is what EventName answers for two names that are not empty.
var eventRe = regexp.MustCompile("^`(?:[^`]|``)+`\\.`(?:[^`]|``)+`$")

// EventName is how an entry of EventsOff names an event, and how a statement
// does: `schema`.`name`. The quotes are needed because a dot is allowed in
// both names.
func EventName(schema, name string) string {
	quote := func(s string) string { return "`" + strings.ReplaceAll(s, "`", "``") + "`" }
	return quote(schema) + "." + quote(name)
}

// check says what makes r no record. Save and Load both ask, so nothing that
// a reader would act on wrongly is written, and nothing of the kind is read.
// A field this version does not know is ignored; a version that changes what
// a record means has to use a new word for State or Use, which is refused
// here.
func (r Record) check() error {
	switch {
	case !ValidFolder(r.Folder):
		return fmt.Errorf("%q is not a folder name", r.Folder)
	case !ValidService(r.Service):
		return fmt.Errorf("%q is not a service name", r.Service)
	case !slices.Contains(states, r.State):
		return fmt.Errorf("unknown state %q", string(r.State))
	case r.Use != UseFiles && r.Use != UseReplica:
		return fmt.Errorf("unknown use %q", string(r.Use))
	case r.Data != "" && !dataRe.MatchString(r.Data):
		return fmt.Errorf("%q does not name a replica's data", r.Data)
	case r.Old != "" && !dataRe.MatchString(r.Old):
		return fmt.Errorf("%q does not name a replica's data", r.Old)
	case r.Old != "" && r.Old == r.Data:
		// What is out of use is moved away, and removed one day.
		return errors.New("the same data is in use and out of use")
	case r.Use == UseReplica && r.Data == "":
		return errors.New("a replica is in use and no data is named")
	case r.State == Replicating && r.Use != UseReplica:
		// The node would report a replica while a promotion starts from the files.
		return errors.New("it says replicating, and the replica is not what is used")
	case r.Exclude && (r.Use != UseReplica || r.Files):
		// Otherwise the node could end with neither copy.
		return errors.New("the files are left out, but the replica is not what is used, or the files are called complete")
	case r.Mark != "" && !uuidRe.MatchString(r.Mark): // it becomes part of a statement
		return errors.New("the mark is not a UUID")
	case r.Source != "" && !uuidRe.MatchString(r.Source):
		return errors.New("the source is not a server's UUID")
	}
	for _, e := range r.EventsOff {
		if !eventRe.MatchString(e) || !utf8.ValidString(e) {
			return fmt.Errorf("%q does not name an event", e)
		}
	}
	return nil
}

// Load reads the record of a site's database folder. false without an error
// means that there is none; a record that cannot be read or is not valid is
// an error.
func Load(dataDir, site, folder string) (Record, bool, error) {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return Record{}, false, err
	}
	defer root.Close()
	return load(root, site, folder)
}

// Save writes r as the record of its folder, in one step. replaced says
// whether r is the record now, also when there is an error:
//
//   - false and an error: nothing changed, the record before it stands;
//   - true and an error: r is in place and every Load returns it, but a power
//     loss may still bring back the one before it. What either of the two
//     names has to stay until a Save returned no error.
func Save(dataDir, site string, r Record) (replaced bool, err error) {
	root, err := open(dataDir, site, r.Folder)
	if err != nil {
		return false, err
	}
	defer root.Close()
	if err := r.check(); err != nil {
		return false, fmt.Errorf("dbreplica: not a record for %s/%s: %w", site, r.Folder, err)
	}
	if len(r.EventsOff) > MaxEventsOff {
		return false, fmt.Errorf("dbreplica: not a record for %s/%s: more than %d events", site, r.Folder, MaxEventsOff)
	}
	b, err := json.Marshal(r)
	if err != nil {
		return false, err
	}
	replaced, err = writeDurable(root, recordPath(site, r.Folder), append(b, '\n'))
	if replaced && err != nil {
		err = fmt.Errorf("dbreplica: the new record of %s/%s is in place, but a power loss may still undo it: %w", site, r.Folder, err)
	}
	return replaced, err
}

// SiteRecords is what List found of one site.
type SiteRecords struct {
	Records    []Record // the ones that could be read, sorted by folder
	Unreadable []string // the folders of the others, sorted; none when Err says that the site could not be listed
	// Err says that a record is there and could not be read. A database
	// missing from Records may then have a replica.
	Err error
}

// List reads every record, by site. A site is in the map as soon as it has a
// folder here, also without a record: it may hold the operator's switch, a
// first copy that was cut, or a record that cannot be read, which its Err
// says. Names that are not a site's or a folder's are ignored.
//
// The error is every site's Err together, or says that the sites could not be
// listed at all; the map is nil then.
func List(dataDir string) (map[string]SiteRecords, error) {
	root, err := os.OpenRoot(dataDir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	sites, err := folders(root, Dir, ValidSite)
	if err != nil {
		return nil, err
	}
	all := map[string]SiteRecords{}
	var errs []error
	for _, site := range sites {
		all[site] = siteRecords(root, site)
		errs = append(errs, all[site].Err)
	}
	return all, errors.Join(errs...)
}

// ListSite is List for one site. One this node has nothing of has no records.
func ListSite(dataDir, site string) SiteRecords {
	root, err := open(dataDir, site)
	if err != nil {
		return SiteRecords{Err: err}
	}
	defer root.Close()
	return siteRecords(root, site)
}

// Excluded names the folders of a site that this node leaves out of file
// replication, sorted. One record that cannot be read makes the whole answer
// an error.
func Excluded(dataDir, site string) ([]string, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	s := siteRecords(root, site)
	if s.Err != nil {
		return nil, s.Err
	}
	var out []string
	for _, r := range s.Records {
		if r.Exclude {
			out = append(out, r.Folder)
		}
	}
	return out, nil
}

// RemoveSite removes all this node keeps of a site: records, data and the
// operator's switch.
func RemoveSite(dataDir, site string) error {
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	// A link in the place of one of these folders goes as a link: what lies
	// behind it is not this site's.
	rel := path.Join(Dir, site)
	if own, err := ownOrGone(root, rel); err != nil {
		return err
	} else if !own {
		return remove(root, rel)
	}
	names, err := folders(root, rel, ValidFolder)
	if err != nil {
		return err
	}
	for _, folder := range names {
		if own, err := ownOrGone(root, path.Join(rel, folder)); err != nil {
			return err
		} else if !own {
			continue // the removal below takes it
		}
		if err := remove(root, recordPath(site, folder)); err != nil {
			return err
		}
	}
	return retry(func() error { return root.RemoveAll(path.Join(Dir, site)) })
}

// ownOrGone reports whether rel is a folder itself, or nothing is there.
func ownOrGone(root *os.Root, rel string) (bool, error) {
	fi, err := root.Lstat(rel)
	if errors.Is(err, fs.ErrNotExist) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return fi.IsDir(), nil
}

// RemoveRecord removes the record of a site's database folder, and the replaced
// passwords of its replica, which nobody asks any more. Every copy beside it
// stays, for example one that is kept for a while because it holds transactions
// nobody else has.
func RemoveRecord(dataDir, site, folder string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	return errors.Join(remove(root, recordPath(site, folder)), dropPasswords(root, site, folder))
}

// RemoveFolder removes the record of a site's database folder and every copy
// beside it, also the ones that are kept for a while. The operator's switch
// for the site stays.
func RemoveFolder(dataDir, site, folder string) error {
	root, err := open(dataDir, site, folder)
	if err != nil {
		return err
	}
	defer root.Close()
	if err := remove(root, recordPath(site, folder)); err != nil {
		return err
	}
	return retry(func() error { return root.RemoveAll(path.Join(Dir, site, folder)) })
}

// SwitchedOff reports whether the operator turned the replicas of one site
// off on this node.
func SwitchedOff(dataDir, site string) (bool, error) {
	root, err := open(dataDir, site)
	if err != nil {
		return false, err
	}
	defer root.Close()
	rel := path.Join(Dir, site, offName)
	return present(root, rel, func() error {
		_, err := root.Lstat(rel)
		return err
	})
}

// SetSwitchedOff turns the replicas of one site off on this node, or on
// again. The site needs no record for it. After an error it may be either;
// setting it again is safe.
func SetSwitchedOff(dataDir, site string, off bool) error {
	root, err := open(dataDir, site)
	if err != nil {
		return err
	}
	defer root.Close()
	rel := path.Join(Dir, site, offName)
	if !off {
		return remove(root, rel)
	}
	_, err = writeDurable(root, rel, nil)
	return err
}
