//go:build ee

package containers

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

// statusNames are columns of SHOW REPLICA STATUS, in an order of their own:
// the ones that are read, and two that are not.
var statusNames = []string{
	"Channel_Name", "Replica_IO_State", "Replica_IO_Running", "Replica_SQL_Running", "Replicate_Do_DB", "Replicate_Ignore_DB",
	"Replicate_Do_Table", "Replicate_Ignore_Table", "Replicate_Wild_Do_Table", "Replicate_Wild_Ignore_Table", "Last_IO_Errno",
	"Last_SQL_Errno", "Last_SQL_Error", "Replicate_Ignore_Server_Ids", "Retrieved_Gtid_Set", "Replicate_Rewrite_DB",
}

// statusRow is a row of statusNames, empty but for what set says.
func statusRow(set map[string]string) []string {
	row := make([]string, len(statusNames))
	for i, n := range statusNames {
		row[i] = set[n]
	}
	return row
}

func TestWhatAReplicaSaysOfItself(t *testing.T) {
	values := func(v ...string) [][]string { return [][]string{replicaValues, v} }
	good := values(uuidOne+":1-5,\n"+markOne+":1", "OFF", "STRICT", "4")
	runs := map[string]string{"Replica_IO_Running": "Yes", "Replica_SQL_Running": "Yes", "Last_IO_Errno": "0", "Last_SQL_Errno": "0"}
	with := func(over map[string]string) [][]string {
		all := map[string]string{}
		for _, m := range []map[string]string{runs, over} {
			for k, v := range m {
				all[k] = v
			}
		}
		return append(slices.Clone(good), statusNames, statusRow(all))
	}
	set := mustSet(t, uuidOne+":1-5,"+markOne+":1")

	for name, c := range map[string]struct {
		rows [][]string
		want replicaState
	}{
		"no channel": {good, replicaState{workers: 4}},
		"both run":   {with(nil), replicaState{workers: 4, channel: true, receiving: threadRuns, applying: threadRuns}},
		"something is still to be applied": {with(map[string]string{"Retrieved_Gtid_Set": uuidOne + ":3-9,\n" + markOne + ":2"}),
			replicaState{workers: 4, channel: true, receiving: threadRuns, applying: threadRuns, received: mustSet(t, uuidOne+":3-9,"+markOne+":2")}},
		"no connection": {with(map[string]string{"Replica_IO_Running": "Connecting", "Last_IO_Errno": "2003"}),
			replicaState{workers: 4, channel: true, receiving: threadConnecting, applying: threadRuns, receiveErr: 2003}},
		"it cannot apply a change": {with(map[string]string{"Replica_SQL_Running": "No", "Last_SQL_Errno": "1062", "Last_SQL_Error": "a row of the customer's"}),
			replicaState{workers: 4, channel: true, receiving: threadRuns, applyErr: 1062}},
		"another channel first": {append(slices.Clone(good), statusNames,
			statusRow(map[string]string{"Channel_Name": "own", "Replica_IO_Running": "No", "Replica_SQL_Running": "No", "Last_IO_Errno": "9", "Last_SQL_Errno": "9"}),
			statusRow(runs)),
			replicaState{workers: 4, channel: true, receiving: threadRuns, applying: threadRuns}},
		"one thread, errors are skipped": {values(uuidOne+":1-5,"+markOne+":1", "1062", "STRICT", "1"), replicaState{workers: 1, filtered: true}},
		"any change is forced":           {values(uuidOne+":1-5,"+markOne+":1", "OFF", "IDEMPOTENT", "4"), replicaState{workers: 4, filtered: true}},
	} {
		got, err := readReplicaState(c.rows)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got.set.String() != set.String() {
			t.Errorf("%s: the set is %q", name, got.set)
		}
		got.set, got.executed = nil, ""
		if got.String() != c.want.String() {
			t.Errorf("%s:\n got %+v\nwant %+v", name, got, c.want)
		}
	}
	for _, filter := range []string{"Replicate_Do_DB", "Replicate_Ignore_DB", "Replicate_Do_Table", "Replicate_Ignore_Table",
		"Replicate_Wild_Do_Table", "Replicate_Wild_Ignore_Table", "Replicate_Rewrite_DB", "Replicate_Ignore_Server_Ids"} {
		if got, err := readReplicaState(with(map[string]string{filter: "shop"})); err != nil || !got.filtered {
			t.Errorf("%s: %+v, %v", filter, got, err)
		}
	}

	// None of these may be read as "it has no channel" or "it stands still".
	less := with(nil)
	less[2], less[3] = less[2][:len(less[2])-1], less[3][:len(less[3])-1]
	for name, rows := range map[string][][]string{
		"nothing":               nil,
		"no values":             {replicaValues},
		"values without names":  {good[1]},
		"other names":           {{"a", "b", "c", "d"}, good[1]},
		"no set":                values("NULL", "OFF", "STRICT", "4"),
		"no number of threads":  values("", "OFF", "STRICT", "NULL"),
		"names without a row":   append(slices.Clone(good), statusNames),
		"a column less":         less,
		"a row that is shorter": append(slices.Clone(good), statusNames, statusRow(runs)[:5]),
		"a word it has not":     with(map[string]string{"Replica_IO_Running": "Maybe"}),
		"no set it received":    with(map[string]string{"Retrieved_Gtid_Set": "NULL"}),
		"no error number":       with(map[string]string{"Last_SQL_Errno": ""}),
		"only another channel":  with(map[string]string{"Channel_Name": "own"}),
	} {
		if got, err := readReplicaState(rows); err == nil {
			t.Errorf("%s is read as %+v", name, got)
		}
	}
}

func TestWhatAPrimarySaysOfItself(t *testing.T) {
	status := []string{"binlog.000012", "157", "", "", uuidTwo + ":1-9"}
	rows := [][]string{{strings.ToUpper(uuidTwo), uuidTwo + ":1-9"}, status, {"shop", "nightly"}, {"shop", "a`b"}}
	got, err := readPrimaryState(rows)
	if err != nil {
		t.Fatal(err)
	}
	if got.server != uuidTwo || got.set.String() != uuidTwo+":1-9" || got.log != 12 ||
		!slices.Equal(got.eventsOff, []string{"`shop`.`nightly`", "`shop`.`a``b`"}) {
		t.Errorf("it is read as %+v", got)
	}
	if got, err := readPrimaryState([][]string{{uuidOne, ""}, {"my.log.1000001", "4", "", "", ""}}); err != nil || got.log != 1000001 || len(got.set) != 0 {
		t.Errorf("a new server is read as %+v, %v", got, err)
	}
	for name, rows := range map[string][][]string{
		"nothing":            nil,
		"no server":          {{"NULL", uuidTwo + ":1-9"}, status},
		"no set":             {{uuidTwo, "x"}, status},
		"no log":             {{uuidTwo, uuidTwo + ":1-9"}},
		"an event, no log":   {{uuidTwo, uuidTwo + ":1-9"}, {"shop", "nightly"}},
		"a log with no name": {{uuidTwo, uuidTwo + ":1-9"}, {"binlog", "157", "", "", ""}},
		"half an event":      {{uuidTwo, uuidTwo + ":1-9"}, status, {"shop"}},
	} {
		if got, err := readPrimaryState(rows); err == nil {
			t.Errorf("%s is read as %+v", name, got)
		}
	}
}

// What a customer calls an event must not keep his database from being
// followed.
func TestMoreEventsThanARecordHolds(t *testing.T) {
	rows := [][]string{{uuidTwo, ""}, {"binlog.000002", "157", "", "", ""}, {"shop", "bad\xff"}, {"shop", ""}}
	for i := range 2 * dbreplica.MaxEventsOff {
		rows = append(rows, []string{"shop", "e" + strings.Repeat("x", i%7) + string(rune('a'+i%26))})
	}
	got, err := readPrimaryState(rows)
	if err != nil || len(got.eventsOff) != dbreplica.MaxEventsOff {
		t.Fatalf("%d events, %v", len(got.eventsOff), err)
	}
	dir := t.TempDir()
	mkdirs(t, dir, "cluster/node")
	rec := dbreplica.Record{Folder: "db", Service: "db", State: dbreplica.Waiting, EventsOff: got.eventsOff}
	if _, err := dbreplica.Save(dir, siteA, rec); err != nil {
		t.Errorf("no record takes them: %v", err)
	}
}

func TestTheCheck(t *testing.T) {
	const sofar = uuidOne + ":1-5," + markOne + ":1-3"
	rec := dbreplica.Record{Mark: markOne, Source: uuidOne, Log: 7}
	for name, c := range map[string]struct {
		replica, server, primary string
		log                      uint64
		filtered                 bool
		want                     dbreplica.Reason
	}{
		"the same":               {sofar, uuidOne, sofar, 7, false, ""},
		"it is behind":           {uuidOne + ":1-2," + markOne + ":1", uuidOne, sofar, 9, false, ""},
		"another server":         {sofar, uuidTwo, sofar + "," + uuidTwo + ":1-9", 1, false, ""},
		"a transaction too many": {uuidOne + ":1-6", uuidOne, sofar, 7, false, dbreplica.ReasonDiverged},
		// A reset with as many transactions as before leaves the same numbers:
		// only the marks are missing.
		"a reset":                  {sofar, uuidOne, uuidOne + ":1-500", 7, false, dbreplica.ReasonDiverged},
		"a reset of an empty one":  {markOne + ":1", uuidOne, "", 1, false, dbreplica.ReasonDiverged},
		"an imported history":      {sofar, uuidOne, uuidTwo + ":1-90", 8, false, dbreplica.ReasonDiverged},
		"a lower log":              {uuidOne + ":1-5", uuidOne, uuidOne + ":1-5", 6, false, dbreplica.ReasonDiverged},
		"a filter":                 {sofar, uuidOne, sofar, 7, true, dbreplica.ReasonFilteredLog},
		"a filter, and a mismatch": {uuidOne + ":1-6", uuidOne, sofar, 7, true, dbreplica.ReasonDiverged},
	} {
		got := compareServers(rec, replicaState{set: mustSet(t, c.replica), filtered: c.filtered},
			primaryState{server: c.server, set: mustSet(t, c.primary), log: c.log})
		if got != c.want {
			t.Errorf("%s: %q, want %q", name, got, c.want)
		}
	}
}

// mkdirs makes folders below the data directory dir.
func mkdirs(t *testing.T, dir string, folders ...string) {
	t.Helper()
	for _, f := range folders {
		if err := os.MkdirAll(filepath.Join(dir, filepath.FromSlash(f)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
}
