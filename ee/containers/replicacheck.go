//go:build ee

package containers

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// What a replica and its primary are asked, how their answers are read, and
// the check that the two have one history. An answer that is not what the
// server prints is an error, and an error means "not known": never "it has no
// channel", and never "it has no transactions".

// replicaQuestion is asked on the replica, with the names of the columns.
const replicaQuestion = "SELECT @@GLOBAL.gtid_executed AS executed, @@GLOBAL.replica_skip_errors AS skipped, " +
	"@@GLOBAL.replica_exec_mode AS mode, @@GLOBAL.replica_parallel_workers AS workers; " + channelQuestion

var replicaValues = []string{"executed", "skipped", "mode", "workers"}

// statusFilters are the columns of SHOW REPLICA STATUS that say what is left
// out or renamed. A replica of ours has nothing in any of them.
var statusFilters = []string{
	"Replicate_Do_DB", "Replicate_Ignore_DB", "Replicate_Do_Table", "Replicate_Ignore_Table",
	"Replicate_Wild_Do_Table", "Replicate_Wild_Ignore_Table", "Replicate_Rewrite_DB", "Replicate_Ignore_Server_Ids",
}

// threadState is what one of a replica's two threads does.
type threadState string

const (
	threadStill      threadState = ""
	threadConnecting threadState = "Connecting" // only the one that receives
	threadRuns       threadState = "Yes"
)

// replicaState is a replica as its server describes it.
type replicaState struct {
	set      gtidSet // what it has: what it applied
	executed string  // the same, in its own words
	workers  int     // threads that apply
	filtered bool    // it leaves something out, or passes over errors

	channel              bool // it knows a primary; the rest is empty without
	receiving, applying  threadState
	receiveErr, applyErr int // MySQL's number for what ended a thread
	// received is what came from the primary since the server was started, applied
	// or not. The last of it may have come in part.
	received gtidSet
}

// String is what a test compares and a log may show.
func (s replicaState) String() string {
	return fmt.Sprintf("%q workers=%d filtered=%v channel=%v received=%q receiving=%q/%d applying=%q/%d",
		s.set, s.workers, s.filtered, s.channel, s.received, s.receiving, s.receiveErr, s.applying, s.applyErr)
}

var errReplicaAnswer = errors.New("the replica's server did not answer what it was asked")

// readReplicaState reads the answer to replicaQuestion.
func readReplicaState(rows [][]string) (replicaState, error) {
	no := func() (replicaState, error) { return replicaState{}, errReplicaAnswer }
	if len(rows) < 2 || !slices.Equal(rows[0], replicaValues) || len(rows[1]) != len(replicaValues) {
		return no()
	}
	v := rows[1]
	set, err := parseGTIDs(v[0])
	if err != nil {
		return no()
	}
	s := replicaState{set: set, executed: v[0], filtered: v[1] != "OFF" || v[2] != "STRICT"}
	if s.workers, err = strconv.Atoi(v[3]); err != nil {
		return no()
	}
	if err := s.readChannel(rows[2:]); err != nil {
		return no()
	}
	return s, nil
}

// channelQuestion is the part of replicaQuestion that is about the channel.
const channelQuestion = "SHOW REPLICA STATUS"

// readChannel reads the answer to channelQuestion.
func (s *replicaState) readChannel(rows [][]string) (err error) {
	if len(rows) == 0 {
		return nil // an answer that was cut is an error of the client's
	}
	names := rows[0]
	for _, row := range rows[1:] {
		if len(row) != len(names) {
			return errReplicaAnswer
		}
		missing := false
		col := func(name string) string {
			i := slices.Index(names, name)
			if i < 0 {
				missing = true
				return ""
			}
			return row[i]
		}
		if col("Channel_Name") != "" {
			continue
		}
		s.channel = true
		s.receiving, s.applying = threadState(col("Replica_IO_Running")), threadState(col("Replica_SQL_Running"))
		if s.received, err = parseGTIDs(col("Retrieved_Gtid_Set")); err != nil {
			return errReplicaAnswer
		}
		var rerr, aerr error
		s.receiveErr, rerr = strconv.Atoi(col("Last_IO_Errno"))
		s.applyErr, aerr = strconv.Atoi(col("Last_SQL_Errno"))
		for _, f := range statusFilters {
			s.filtered = s.filtered || col(f) != ""
		}
		for t, may := range map[*threadState][]threadState{&s.receiving: {"No", threadConnecting, threadRuns}, &s.applying: {"No", threadRuns}} {
			missing = missing || !slices.Contains(may, *t)
			if *t == "No" {
				*t = threadStill
			}
		}
		if missing || rerr != nil || aerr != nil {
			return errReplicaAnswer
		}
		return nil
	}
	return errReplicaAnswer // it has names, and no channel that is ours
}

// primaryQuestion is asked on the primary, in one session. The events are the
// ones that do not run there: a server that takes its place must not run them
// either.
var primaryQuestion = "SELECT @@server_uuid, @@GLOBAL.gtid_executed; SHOW BINARY LOG STATUS; " +
	"SELECT event_schema, event_name FROM information_schema.events WHERE status <> 'ENABLED' " +
	"ORDER BY event_schema, event_name LIMIT " + strconv.Itoa(dbreplica.MaxEventsOff)

// hangingQuestion counts the statements of the replicas' account that do not
// end on the primary. When its disk is full whoever writes to the binary log
// waits, and with him whoever asks for its state; the server does not notice
// that the client is gone. This one asks neither.
var hangingQuestion = "SELECT COUNT(*) FROM information_schema.processlist WHERE user='" + dbreplica.User +
	"' AND command='Query' AND time>=10 AND id<>CONNECTION_ID()"

// primaryState is a primary as its server describes it.
type primaryState struct {
	server    string // its UUID, in lower case
	set       gtidSet
	log       uint64   // the number of the binary log it writes
	eventsOff []string // as dbreplica.EventName has them, at most dbreplica.MaxEventsOff
}

var (
	errPrimaryAnswer = errors.New("the primary's server did not answer what it was asked")

	binaryLogRe = regexp.MustCompile(`\.(\d+)$`)
)

// readPrimaryState reads the answer to primaryQuestion.
func readPrimaryState(rows [][]string) (primaryState, error) {
	no := func() (primaryState, error) { return primaryState{}, errPrimaryAnswer }
	if len(rows) < 2 || len(rows[0]) != 2 || len(rows[1]) != 5 {
		return no()
	}
	p := primaryState{server: strings.ToLower(rows[0][0])}
	set, err := parseGTIDs(rows[0][1])
	if err != nil || !gtidUUIDRe.MatchString(p.server) {
		return no()
	}
	p.set = set
	file := binaryLogRe.FindStringSubmatch(rows[1][0])
	if file == nil {
		return no()
	}
	if p.log, err = strconv.ParseUint(file[1], 10, 64); err != nil {
		return no()
	}
	for _, e := range rows[2:] {
		if len(e) != 2 {
			return no()
		}
		// A name that a record cannot hold would keep the whole of it from
		// being saved.
		if len(p.eventsOff) < dbreplica.MaxEventsOff && e[0] != "" && e[1] != "" && utf8.ValidString(e[0]+e[1]) {
			p.eventsOff = append(p.eventsOff, dbreplica.EventName(e[0], e[1]))
		}
	}
	return p, nil
}

// compareServers is the check a replica has to pass before it gets anything
// from a server: "" when that server has everything the replica has, and the
// replica takes everything. r has to be asked before p, or a transaction that
// came in between would look like one the primary does not have.
//
// The numbers of a server's transactions begin again after a reset, or in a
// data folder that somebody put back. Two things tell that from a primary that
// went on: the marks, which it lacks then, and its logs, whose numbers never
// go down.
func compareServers(rec dbreplica.Record, r replicaState, p primaryState) dbreplica.Reason {
	switch {
	case !p.set.has(r.set), strings.EqualFold(p.server, rec.Source) && p.log < rec.Log:
		return dbreplica.ReasonDiverged
	case r.filtered:
		return dbreplica.ReasonFilteredLog
	}
	return ""
}
