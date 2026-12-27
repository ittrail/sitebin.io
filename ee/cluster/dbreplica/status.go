//go:build ee

package dbreplica

import (
	"cmp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Reason is the word for why a database has no replica, or why its replica
// does not go on. The words travel between nodes; Text is for people.
type Reason string

const (
	// The database cannot have one as it is set up.
	ReasonPostgres      Reason = "postgres"
	ReasonWrapper       Reason = "wrapper"
	ReasonNoVolume      Reason = "no-volume"
	ReasonSharedVolume  Reason = "shared-volume"
	ReasonOwnInitFile   Reason = "own-init-file"
	ReasonOwnDatadir    Reason = "own-datadir"
	ReasonFilteredLog   Reason = "filtered-log"
	ReasonNoBinaryLog   Reason = "no-binary-log"
	ReasonMountInTheWay Reason = "mount-in-the-way"
	ReasonNotInnoDB     Reason = "not-innodb"
	// The project replicates by itself, which the settings would break.
	ReasonOwnReplication Reason = "own-replication"
	// Its command has the server write into a folder that a replica only
	// reads or does not have.
	ReasonWritesElsewhere Reason = "writes-elsewhere"
	// Its command has an option of a plugin that a new server does not know yet.
	ReasonUnknownOption Reason = "unknown-option"

	// Its server does not run with the settings yet, or not with all.
	ReasonRestartNeeded      Reason = "restart-needed"
	ReasonSettingsOverridden Reason = "settings-overridden"
	ReasonTLSOff             Reason = "tls-off"
	// It did not start with them, and was started without them.
	ReasonSettingsRefused Reason = "settings-refused"

	// The nodes.
	ReasonOff          Reason = "off"
	ReasonWriterOff    Reason = "writer-off"
	ReasonWriterTooOld Reason = "writer-too-old"
	ReasonNewerVersion Reason = "newer-version"
	ReasonStopped      Reason = "stopped"
	ReasonNoRoom       Reason = "no-room"
	ReasonNoMemory     Reason = "no-memory"
	ReasonEngine       Reason = "engine"
	// A replica's data goes into the site by a rename.
	ReasonOtherFileSystem Reason = "other-file-system"

	// The replica itself.
	ReasonNoConnection Reason = "no-connection"
	ReasonNoAccount    Reason = "no-account"
	// A statement of the owner's that runs at each login fails for the
	// account, which ends its connection.
	ReasonInitConnect Reason = "init-connect"
	// The writer's server runs and lets writes wait, as it does on a full disk.
	ReasonWritesHang   Reason = "writes-hang"
	ReasonCloneRefused Reason = "clone-refused"
	ReasonGaveUp       Reason = "gave-up"
	ReasonDiverged     Reason = "diverged"
	ReasonLogPurged    Reason = "log-purged"
	ReasonApplierError Reason = "applier-error"
	ReasonMemoryLimit  Reason = "memory-limit"
	ReasonEmpty        Reason = "empty"

	// Which copy a node has.
	ReasonNoCopy        Reason = "no-copy"
	ReasonUnreadable    Reason = "unreadable"
	ReasonTakingOver    Reason = "taking-over"
	ReasonContainersOff Reason = "containers-off"
	ReasonUnknown       Reason = "unknown"

	// Why a copy that is out of use is kept.
	ReasonReplaced        Reason = "replaced"
	ReasonOlderVersion    Reason = "older-version"
	ReasonInterrupted     Reason = "interrupted"
	ReasonInTheWay        Reason = "in-the-way"
	ReasonNoContainerSite Reason = "no-container-site"
	ReasonRecordSetAside  Reason = "record-set-aside"
	// Its making was cut, or no record says that it was not: no database starts
	// from it.
	ReasonUnfinished Reason = "unfinished"

	// What keeps such a copy past its time.
	ReasonInUse    Reason = "in-use"
	ReasonLocked   Reason = "locked"
	ReasonOnlyCopy Reason = "only-copy"
)

// reasonTexts go after a colon or into brackets.
var reasonTexts = map[Reason]string{
	ReasonPostgres:        "PostgreSQL",
	ReasonWrapper:         "its command does not start mysqld directly",
	ReasonNoVolume:        "its data is not in a folder of the project",
	ReasonSharedVolume:    "another service mounts its data folder, too",
	ReasonOwnInitFile:     "its command names an init file",
	ReasonOwnDatadir:      "its command names another data folder",
	ReasonFilteredLog:     "its settings filter what is replicated",
	ReasonNoBinaryLog:     "its binary log is switched off",
	ReasonMountInTheWay:   "one of its mounts covers a system folder that a replica needs",
	ReasonNotInnoDB:       "it has tables that are not InnoDB",
	ReasonWritesElsewhere: "its command has the server write outside its data folder",
	ReasonOwnReplication:  "the project replicates it by itself",
	ReasonUnknownOption:   "its command has an option that a new server does not know; with loose- before its name the server starts anyway",

	ReasonRestartNeeded:      "it gets the settings for it at the project's next start",
	ReasonSettingsOverridden: "its server runs with other settings than a replica needs",
	ReasonTLSOff:             "its server has TLS switched off",
	ReasonSettingsRefused:    "its server does not start with the settings for it",

	ReasonOff:          "the operator turned it off",
	ReasonWriterOff:    "replicas are turned off on the writer",
	ReasonWriterTooOld: "the writer runs a version that has no replicas",
	ReasonNewerVersion: "its MySQL on the writer is newer than the follower's",
	ReasonStopped:      "the project is not running",
	ReasonNoRoom:       "there is too little free disk space",
	ReasonNoMemory:     "there is too little free memory",
	ReasonEngine:       "the container engine reported an error",

	ReasonOtherFileSystem: "this node keeps its replicas on another file system than the sites",

	ReasonNoConnection: "it has no connection to the database on the writer",
	ReasonNoAccount:    "the account for it cannot sign in",
	ReasonInitConnect:  "its server's init_connect fails for the account it signs in with",
	ReasonWritesHang:   "writes to the writer's database do not end; its disk may be full",
	ReasonCloneRefused: "the server refused to be copied",
	ReasonGaveUp:       "the first copy failed several times in a row",
	ReasonDiverged:     "it holds transactions that the writer's database does not have",
	ReasonLogPurged:    "the writer's database no longer has the log it needs",
	ReasonApplierError: "it could not apply a change",
	ReasonMemoryLimit:  "the kernel ended its server at the memory limit",
	ReasonEmpty:        "its folder on the writer is empty",

	ReasonNoCopy:        "this node has no complete copy of it",
	ReasonUnreadable:    "this node's record of it cannot be read",
	ReasonTakingOver:    "it is still being moved from this node's replica into the site's files",
	ReasonContainersOff: "containers are off on this node (SITEBIN_CONTAINERS), so nothing moves it into the site's files",
	ReasonUnknown:       "this node cannot tell which databases it has",

	ReasonReplaced:        "a newer copy took its place",
	ReasonOlderVersion:    "an older version of Sitebin ran on this node meanwhile",
	ReasonInterrupted:     "another node became the writer while this copy was taken over",
	ReasonInTheWay:        "it lay where the replica belonged",
	ReasonNoContainerSite: "the site is not in container mode any more",
	ReasonRecordSetAside:  "the record that said whether it was in use could not be read",
	ReasonUnfinished:      "nothing says that it was ever finished",

	ReasonInUse:    "this node is putting a copy of this database to use",
	ReasonLocked:   "the site is locked",
	ReasonOnlyCopy: "no node serves this database",
}

// maxUnknownReason bounds, in characters, a word this version does not know.
const maxUnknownReason = 64

// Text says r for people. A word this version does not know, which only a
// node of another version sends, shows as itself, cut and without anything
// that is not a printable character.
func (r Reason) Text() string {
	if t, ok := reasonTexts[r]; ok {
		return t
	}
	var b strings.Builder
	n := 0
	for _, c := range string(r) {
		if n == maxUnknownReason {
			break
		}
		if c == utf8.RuneError || !unicode.IsPrint(c) {
			c = '?'
		}
		b.WriteRune(c)
		n++
	}
	return b.String()
}

// Status is a database's replica as a node reports it.
type Status struct {
	Site    string        `json:"site"`
	Service string        `json:"service"`
	State   State         `json:"state"`
	Reason  Reason        `json:"reason,omitempty"`
	Since   time.Time     `json:"since,omitzero"`
	Behind  time.Duration `json:"behind,omitempty"`
	// LimitMB is the memory limit the kernel ended the replica's server at,
	// with ReasonMemoryLimit.
	LimitMB int `json:"limit_mb,omitempty"`
	// Aside names the files, beside the database's record on this node, with
	// earlier records that could not be read.
	Aside string `json:"aside,omitempty"`
}

// MaxStatuses is how many a node reports at most.
const MaxStatuses = 100

// Worst returns the first max of all, sorted from the worst state (broken,
// waiting, seeding, none, replicating) to the best, then by site and service.
// A state this version does not know comes before all of them.
func Worst(all []Status, max int) []Status {
	out := slices.Clone(all)
	slices.SortStableFunc(out, func(a, b Status) int {
		return cmp.Or(
			cmp.Compare(slices.Index(states, a.State), slices.Index(states, b.State)),
			cmp.Compare(a.Site, b.Site),
			cmp.Compare(a.Service, b.Service),
		)
	})
	if max < 0 {
		max = 0
	}
	return out[:min(len(out), max)]
}
