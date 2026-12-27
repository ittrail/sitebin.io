//go:build ee

package dbreplica

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
)

const (
	// User is the account a replica signs in with, on every server.
	User = "sitebin_replica"
	// InitFile is where a database's container finds AccountSQL.
	InitFile = "/etc/sitebin/account.sql"
)

// ServerID is the MySQL server_id of a node's primaries or replicas. A server
// ignores events that carry its own id, so a node that was the writer must
// not have the same one as a replica. Primaries have an odd id and replicas an
// even one, so no replica shares its id with any node's primary.
func ServerID(node string, primary bool) uint32 {
	role := "replica"
	if primary {
		role = "primary"
	}
	sum := sha256.Sum256([]byte(node + "\x00" + role))
	return roleID(binary.BigEndian.Uint32(sum[:]), primary)
}

func roleID(sum uint32, primary bool) uint32 {
	if primary {
		return sum | 1
	}
	if sum &^= 1; sum == 0 {
		return 2 // with 0 a server refuses to replicate
	}
	return sum
}

// PrimaryFlags are the settings a database needs to have replicas. They go to
// the end of the service's command: mysqld takes the last of two, and the
// command line over every option file. logSwitchedOff says that the command
// itself switches the binary log off; only then is a name forced, because it
// would orphan the logs of a customer who chose another.
func PrimaryFlags(node string, logSwitchedOff bool) []string {
	return serverFlags(ServerID(node, true), logSwitchedOff)
}

// TimeZoneFlag is for a server on a folder without a database's own tables: the
// zones' names are in them, and with one it does not know mysqld ends.
const TimeZoneFlag = "--default-time-zone=SYSTEM"

// ReplicaFlags are PrimaryFlags with the replica's own id, and what makes the
// server a replica: read-only, without a listener, and strict about what it
// applies. They too follow the service's own command.
//
// An option that only acts on a replica does nothing at the primary, so a value
// for it went unnoticed there. Each one that could stop a replica for good,
// make it another database than the primary or fill the disk is set here,
// mostly to MySQL's default; those that only make it slower are the service's.
func ReplicaFlags(node string, logSwitchedOff bool) []string {
	return append(serverFlags(ServerID(node, false), logSwitchedOff),
		"--super-read-only=ON",
		"--event-scheduler=OFF",
		"--skip-networking=ON",
		"--mysqlx=OFF",
		// What it applies names the zone it was written in.
		TimeZoneFlag,
		"--relay-log=relay",
		"--relay-log-index=relay.index",
		"--relay-log-purge=ON",
		"--relay-log-recovery=ON",
		"--replica-net-timeout=30",
		"--replica-parallel-workers=4",
		// The commit order can only be kept with this one, and an option file could name the other.
		"--replica-parallel-type=LOGICAL_CLOCK",
		"--replica-preserve-commit-order=ON",
		"--replica-skip-errors=OFF",
		"--replica-exec-mode=STRICT",
		// None: a value that does not fit its column is an error.
		"--replica-type-conversions=",
		"--replica-sql-verify-checksum=ON",
		"--replica-transaction-retries=10",
		// The largest there is: one change above it would end the replication.
		"--replica-max-allowed-packet=1G",
		"--replica-pending-jobs-size-max=128M",
		// Always a folder it can write to; it does not apply anything without one.
		"--replica-load-tmpdir=/tmp",
		// After a shorter one STOP REPLICA fails while a transaction is still being
		// applied, and the replication ends later all the same.
		"--rpl-stop-replica-timeout=31536000",
		// With it a replica that has not applied anything yet cannot recover at its
		// start.
		"--replicate-same-server-id=OFF",
		// Statements that would run with every right whenever it begins to apply.
		"--init-replica=",
		// One that writes fails here at each login, and nobody but Sitebin logs in.
		"--init-connect=",
		// A server that makes a group of its own lifts its read-only mode. The
		// option is only known where the plugin is.
		"--loose-group-replication-start-on-boot=OFF",
		"--socket=/var/run/mysqld/mysqld.sock",
	)
}

func serverFlags(id uint32, logSwitchedOff bool) []string {
	flags := []string{
		"--gtid-mode=ON",
		"--enforce-gtid-consistency=ON",
		"--binlog-format=ROW",
		"--log-replica-updates=ON",
		// With the other one a server that cannot write its log closes it and goes on.
		"--binlog-error-action=ABORT_SERVER",
		// With weaker ones a crash can take rows whose transaction is in the log.
		"--sync-binlog=1",
		"--innodb-flush-log-at-trx-commit=1",
		"--binlog-expire-logs-seconds=86400",
		"--max-binlog-size=64M",
		"--plugin-load-add=mysql_clone.so",
		"--skip-replica-start=ON",
		// Variables saved with SET PERSIST would win over all of these.
		"--persisted-globals-load=OFF",
		"--init-file=" + InitFile,
		"--server-id=" + strconv.FormatUint(uint64(id), 10),
	}
	if logSwitchedOff {
		flags = append(flags, "--log-bin=binlog")
	}
	return flags
}

// AccountSQL is the init file that makes User, one statement per line. It runs
// at every start of a primary and of a replica and stays out of the binary
// log, so it adds no transaction to either. The options against a password
// history let it set the same password each time. password is Password's,
// which needs no quoting.
func AccountSQL(password string) string {
	const (
		account = "'" + User + "'@'%'"
		reuse   = "PASSWORD HISTORY 0 PASSWORD REUSE INTERVAL 0 DAY"
	)
	by := "IDENTIFIED WITH caching_sha2_password BY '" + password + "'"
	return "SET SESSION sql_log_bin=0;\n" +
		"CREATE USER IF NOT EXISTS " + account + " " + by + " " + reuse + ";\n" +
		"ALTER USER " + account + " " + by + " REQUIRE NONE PASSWORD EXPIRE NEVER " + reuse +
		" PASSWORD REQUIRE CURRENT OPTIONAL ACCOUNT UNLOCK;\n" +
		"GRANT RELOAD, REPLICATION SLAVE, REPLICATION CLIENT, PROCESS, REFERENCES, EVENT ON *.* TO " + account + ";\n" +
		"GRANT BACKUP_ADMIN, CLONE_ADMIN, REPLICATION_SLAVE_ADMIN, SYSTEM_VARIABLES_ADMIN ON *.* TO " + account + ";\n"
}

// markBegin and the version 8 behind it, which is for UUIDs of one's own making,
// tell a mark's UUID from a server's, whose version is 1.
const markBegin = "5b17eb1d"

var markRe = regexp.MustCompile("^(?i:" + markBegin + ")-[0-9a-fA-F]{4}-8[0-9a-fA-F]{3}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$")

// NewMark is the UUID of a new replica's marks: empty transactions it commits
// on its primary and gets back through the replication. Nobody else writes
// them, so a primary that lacks one that the replica holds has another history.
func NewMark() string {
	var b [16]byte
	rand.Read(b[:])
	hex.Decode(b[:4], []byte(markBegin))
	b[6] = 0x80 | b[6]&0x0f
	b[8] = 0x80 | b[8]&0x3f
	h := hex.EncodeToString(b[:])
	return h[:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:]
}

// IsMark reports whether uuid is that of some replica's marks. They are no
// changes to a database: no mark is made because of another one.
func IsMark(uuid string) bool { return markRe.MatchString(uuid) }

// MarkSQL commits the empty transaction <mark>:<n> on a primary, in one line.
// mark is a record's, which Save and Load have checked; n counts from 1.
//
// gtid_next cannot be set in a transaction, so the line first ends one that is
// open: with autocommit off, reading is enough to be in one. It rolls back, and
// a session that wrote something has to commit that before. The NO forms are
// there because completion_type could otherwise begin a transaction after
// ROLLBACK or COMMIT, or end the session.
func MarkSQL(mark string, n uint64) string {
	return fmt.Sprintf("ROLLBACK AND NO CHAIN NO RELEASE; SET SESSION gtid_next='%s:%d'; BEGIN; COMMIT AND NO CHAIN NO RELEASE; SET SESSION gtid_next='AUTOMATIC';", mark, n)
}
