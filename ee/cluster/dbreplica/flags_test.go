//go:build ee

package dbreplica

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

const node = "nodeabcdefghijklmnopqrst23"

func TestServerIDDiffersByRoleAndIsNeverZero(t *testing.T) {
	// The same at every start, whatever the version.
	if p, r := ServerID(node, true), ServerID(node, false); p != 338777167 || r != 2033378010 {
		t.Errorf("ServerID = %d and %d", p, r)
	}
	seen := map[uint32]bool{}
	for i := range 1000 {
		n := fmt.Sprintf("node-%d", i)
		p, r := ServerID(n, true), ServerID(n, false)
		// A server ignores events that carry its own number, so no replica may
		// have a number that any node's primary could have.
		if p%2 != 1 || r%2 != 0 || r == 0 {
			t.Fatalf("%s: primary %d, replica %d", n, p, r)
		}
		seen[p], seen[r] = true, true
	}
	if len(seen) != 2000 {
		t.Errorf("%d numbers for 2000 servers", len(seen))
	}
	if got := roleID(1, false); got != 2 {
		t.Errorf("a replica whose sum leaves nothing gets %d", got)
	}
}

const forced = "--gtid-mode=ON --enforce-gtid-consistency=ON --binlog-format=ROW --log-replica-updates=ON --binlog-error-action=ABORT_SERVER " +
	"--sync-binlog=1 --innodb-flush-log-at-trx-commit=1 " +
	"--binlog-expire-logs-seconds=86400 --max-binlog-size=64M --plugin-load-add=mysql_clone.so --skip-replica-start=ON " +
	"--persisted-globals-load=OFF --init-file=/etc/sitebin/account.sql"

func TestPrimaryFlagsGolden(t *testing.T) {
	want := forced + " --server-id=338777167"
	if got := strings.Join(PrimaryFlags(node, false), " "); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	want += " --log-bin=binlog"
	if got := strings.Join(PrimaryFlags(node, true), " "); got != want {
		t.Errorf("with the log switched off:\ngot  %s\nwant %s", got, want)
	}
}

func TestReplicaFlagsGolden(t *testing.T) {
	const own = " --super-read-only=ON --event-scheduler=OFF --skip-networking=ON --mysqlx=OFF --default-time-zone=SYSTEM " +
		"--relay-log=relay --relay-log-index=relay.index --relay-log-purge=ON --relay-log-recovery=ON --replica-net-timeout=30 " +
		"--replica-parallel-workers=4 --replica-parallel-type=LOGICAL_CLOCK --replica-preserve-commit-order=ON " +
		"--replica-skip-errors=OFF --replica-exec-mode=STRICT --replica-type-conversions= --replica-sql-verify-checksum=ON " +
		"--replica-transaction-retries=10 --replica-max-allowed-packet=1G --replica-pending-jobs-size-max=128M " +
		"--replica-load-tmpdir=/tmp --rpl-stop-replica-timeout=31536000 --replicate-same-server-id=OFF --init-replica= --init-connect= --loose-group-replication-start-on-boot=OFF --socket=/var/run/mysqld/mysqld.sock"
	want := forced + " --server-id=2033378010" + own
	if got := strings.Join(ReplicaFlags(node, false), " "); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	// The replica runs with the customer's own flags too, so a log they switch
	// off is switched on again here as well: after a take-over the next
	// follower reads it.
	want = forced + " --server-id=2033378010 --log-bin=binlog" + own
	if got := strings.Join(ReplicaFlags(node, true), " "); got != want {
		t.Errorf("with the log switched off:\ngot  %s\nwant %s", got, want)
	}
}

// The callers append to what they get.
func TestFlagsAreTheCallersOwn(t *testing.T) {
	a := append(PrimaryFlags(node, false), "--one")
	b := append(PrimaryFlags(node, false), "--two")
	if !slices.Contains(a, "--one") || slices.Contains(a, "--two") || !slices.Contains(b, "--two") {
		t.Error("two calls share their list")
	}
}

const password = "Sb1-x9_fbS9of45Wp2_4FShsAS2INkQ5"

func TestAccountSQLLeavesTheBinaryLogAlone(t *testing.T) {
	want := `SET SESSION sql_log_bin=0;
CREATE USER IF NOT EXISTS 'sitebin_replica'@'%' IDENTIFIED WITH caching_sha2_password BY '` + password + `' PASSWORD HISTORY 0 PASSWORD REUSE INTERVAL 0 DAY;
ALTER USER 'sitebin_replica'@'%' IDENTIFIED WITH caching_sha2_password BY '` + password + `' REQUIRE NONE PASSWORD EXPIRE NEVER PASSWORD HISTORY 0 PASSWORD REUSE INTERVAL 0 DAY PASSWORD REQUIRE CURRENT OPTIONAL ACCOUNT UNLOCK;
GRANT RELOAD, REPLICATION SLAVE, REPLICATION CLIENT, PROCESS, REFERENCES, EVENT ON *.* TO 'sitebin_replica'@'%';
GRANT BACKUP_ADMIN, CLONE_ADMIN, REPLICATION_SLAVE_ADMIN, SYSTEM_VARIABLES_ADMIN ON *.* TO 'sitebin_replica'@'%';
`
	got := AccountSQL(password)
	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
	if first, _, _ := strings.Cut(got, "\n"); first != "SET SESSION sql_log_bin=0;" {
		t.Errorf("the first statement is %q", first)
	}
}

func TestAccountSQLIsOneStatementPerLine(t *testing.T) {
	text, ended := strings.CutSuffix(AccountSQL(password), "\n")
	if !ended {
		t.Error("the last line does not end")
	}
	for line := range strings.Lines(text) {
		line = strings.TrimSuffix(line, "\n")
		if strings.Count(line, ";") != 1 || !strings.HasSuffix(line, ";") {
			t.Errorf("not one statement: %q", line)
		}
	}
}

func TestMarkSQL(t *testing.T) {
	want := "ROLLBACK AND NO CHAIN NO RELEASE; SET SESSION gtid_next='" + uuidA + ":42'; BEGIN; COMMIT AND NO CHAIN NO RELEASE; SET SESSION gtid_next='AUTOMATIC';"
	if got := MarkSQL(uuidA, 42); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// The marks of several followers must not call for one another, so each has to
// be told from every transaction a server or an owner makes.
func TestAMarkIsToldFromEveryServer(t *testing.T) {
	seen := map[string]bool{}
	for range 100 {
		m := NewMark()
		if !IsMark(m) || !IsMark(strings.ToUpper(m)) {
			t.Fatalf("%s is not taken for a mark", m)
		}
		if seen[m] {
			t.Fatalf("%s came twice", m)
		}
		seen[m] = true
		if err := (Record{Folder: "db", Service: "db", State: Waiting, Mark: m}).check(); err != nil {
			t.Fatalf("no record takes it: %v", err)
		}
	}
	m := NewMark()
	for name, id := range map[string]string{
		"nothing":                      "",
		"a server, by time":            "3e11fa47-71ca-11e1-9e33-c80aa9429562",
		"a server that began the same": m[:14] + "1" + m[15:],
		"a random one":                 "0f8fad5b-d9cb-469f-a165-70867728950e",
		"only its beginning":           m[:20],
		"with more behind it":          m + "0",
		"with a tag":                   m + ":tag",
	} {
		if IsMark(id) {
			t.Errorf("%s: %q is taken for a mark", name, id)
		}
	}
}
