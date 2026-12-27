//go:build ee

package containers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/dbexec"
)

// A replica has no network listener, so Sitebin talks to it through the mysql
// client in its own container. The same client reaches the primary: Sitebin
// is in the replica's network under the name relayHost and carries what
// arrives there to the writer (replicarelay.go).

const (
	// relayHost is Sitebin's name in a replica's network.
	relayHost     = "sitebin-source"
	replicaSocket = "/var/run/mysqld/mysqld.sock"
)

// relayPorts are the ports of a relay: one for the replica's own connection,
// and one for Sitebin's questions and for the first copy.
var relayPorts = map[dbreplica.StreamUse]int{dbreplica.StreamReplication: 3306, dbreplica.StreamChecks: 3307}

// mysqlClient runs one statement in a database's container, as
// `/bin/sh -c mysqlClient sh <seconds> <where the server is>`. The programs are
// the image's, wherever the project mounts something of its own.
//
//   - The password and the statement are the first two lines of its input. It
//     reads no further: the Engine keeps the input open. One that is cut runs
//     nothing.
//   - The time is the container's own bound. The Engine does not end a command
//     its caller left, and a client that waits for a server that hangs would
//     be one more process at each question.
//   - There is no --raw: a line break in a value comes as \n, and a row stays
//     one line. With --binary-mode nothing in a statement is a command to the
//     client itself, which could run a program.
//   - Its last line is clientDone, and only when the client ended well: an
//     answer that was cut on the way looks like a shorter one.
const mysqlClient = `IFS= read -r MYSQL_PWD && IFS= read -r q && export MYSQL_PWD || exit 97
t=$1
shift
printf '%s\n' "$q" | /usr/bin/timeout -k 5 "$t" /usr/bin/mysql --no-defaults --batch --skip-column-names --binary-mode --connect-timeout=5 --user=` + dbreplica.User + ` "$@" && echo ` + clientDone

const (
	// clientDone is the last line of a client that ended well.
	clientDone = "sitebin-answered-in-full"
	// clientTimedOut is what the image's timeout (coreutils) ends with, and
	// clientKilled when the client did not end by itself then. The kernel's kill for want of memory
	// looks the same.
	clientTimedOut = 124
	clientKilled   = 137
	// clientGrace is how much longer than its caller waits a client may run.
	clientGrace = 5 * time.Second
	// Bounds of what is taken of a client's output. What it complains about
	// is read for one number.
	maxClientRows   = 1 << 20
	maxClientErrors = 64 << 10
)

// replicaSQL runs statements in a replica's container as the account
// dbreplica.User.
type replicaSQL struct {
	eng       dbexec.Engine
	container string // id or name
	password  string
}

// String leaves the password out.
func (q replicaSQL) String() string   { return "the client of " + q.container }
func (q replicaSQL) GoString() string { return q.String() }

// sqlError is a statement that failed: MySQL's number for it, or 0 when the
// client gave none. It has no text, because MySQL's quotes the statement, and
// some of those have the password in them.
type sqlError struct{ Code int }

func (e sqlError) Error() string {
	if e.Code == 0 {
		return "MySQL's client failed and gave no error number"
	}
	return fmt.Sprintf("MySQL error %d", e.Code)
}

var (
	errStatement  = errors.New("a statement is one line of 1 to " + strconv.Itoa(dbexec.MaxStatement) + " bytes")
	errNoPassword = errors.New("there is no password for the replica's account")
	errCutAnswer  = errors.New("the answer of MySQL's client was cut short")
	errMuchOutput = errors.New("MySQL's client answered more than " + strconv.Itoa(maxClientRows) + " bytes")

	clientErrRe = regexp.MustCompile(`(?m)^ERROR (\d{4,5})\b`)
)

// query runs one line of statements on the replica and answers their rows; or,
// with remote, on the primary, through the replica's client and the relay.
// Without a deadline in ctx it has dbexec.DefaultTimeout.
//
// The rows are what a container printed: a caller checks what it uses. A NULL
// is the word NULL, and a set of transactions has line breaks in it.
func (q replicaSQL) query(ctx context.Context, remote bool, statement string) ([][]string, error) {
	if remote {
		return clientQuery(ctx, q.eng, q.container, q.password, statement,
			"--host="+relayHost, "--port="+strconv.Itoa(relayPorts[dbreplica.StreamChecks]), "--ssl-mode=REQUIRED")
	}
	return clientQuery(ctx, q.eng, q.container, q.password, statement, "--socket="+replicaSocket)
}

// queryNamed is query on the replica, with the names of the columns as a row
// before each statement's own. A statement without a row has no names either.
func (q replicaSQL) queryNamed(ctx context.Context, statement string) ([][]string, error) {
	return clientQuery(ctx, q.eng, q.container, q.password, statement, "--socket="+replicaSocket, "--column-names") // of the two, the client takes the last
}

// clientQuery is query with the client's options that say where the server is.
func clientQuery(ctx context.Context, eng dbexec.Engine, container, password, statement string, server ...string) ([][]string, error) {
	if statement == "" || len(statement) > dbexec.MaxStatement || strings.ContainsAny(statement, "\n\x00") {
		return nil, errStatement
	}
	if password == "" || strings.ContainsAny(password, "\n\x00") {
		return nil, errNoPassword
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, dbexec.DefaultTimeout)
		defer cancel()
	}
	until, _ := ctx.Deadline()
	seconds := int64((max(time.Until(until), 0) + clientGrace + time.Second - 1) / time.Second)
	rows, words := clientOutput{max: maxClientRows, full: errMuchOutput}, clientOutput{max: maxClientErrors}
	exit, err := eng.Exec(ctx, container, dbexec.Cmd{
		Argv:   append([]string{"/bin/sh", "-c", mysqlClient, "sh", strconv.FormatInt(seconds, 10)}, server...),
		Stdin:  []byte(password + "\n" + statement + "\n"),
		Stdout: &rows, Stderr: &words,
	})
	switch {
	case err != nil:
		return nil, fmt.Errorf("MySQL's client: %w", err)
	case exit == 0:
		answer, whole := strings.CutSuffix(rows.b.String(), clientDone+"\n")
		if !whole || answer != "" && !strings.HasSuffix(answer, "\n") {
			return nil, errCutAnswer
		}
		return clientRows(answer), nil
	case exit == clientTimedOut, exit == clientKilled && ctx.Err() != nil:
		return nil, fmt.Errorf("MySQL's client: %w", context.DeadlineExceeded)
	}
	code := 0
	if m := clientErrRe.FindSubmatch(words.b.Bytes()); m != nil {
		code, _ = strconv.Atoi(string(m[1])) // four or five digits
	}
	return nil, sqlError{code}
}

// clientOutput keeps the first max bytes it gets. More is the error full, or
// is dropped without one.
type clientOutput struct {
	b    bytes.Buffer
	max  int
	full error
}

func (o *clientOutput) Write(p []byte) (int, error) {
	room := o.max - o.b.Len()
	if len(p) <= room {
		return o.b.Write(p)
	}
	if o.full != nil {
		return 0, o.full
	}
	o.b.Write(p[:room])
	return len(p), nil
}

var clientEscapes = strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\0`, "\x00", `\\`, `\`)

// clientRows reads what mysql --batch prints: a row a line, a tab between
// values, and an escape for each character that would end one.
func clientRows(s string) [][]string {
	var rows [][]string
	for line := range strings.Lines(s) {
		row := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		for i, v := range row {
			row[i] = clientEscapes.Replace(v)
		}
		rows = append(rows, row)
	}
	return rows
}

// sourceSQL tells a replica where its primary is: at the relay, which leads to
// whichever node is the writer. password is dbreplica.Password's, which needs
// no quoting. It tries again every 5 s and never gives up.
func sourceSQL(password string) string {
	return fmt.Sprintf("CHANGE REPLICATION SOURCE TO SOURCE_HOST='%s', SOURCE_PORT=%d, SOURCE_USER='%s', SOURCE_PASSWORD='%s', "+
		"SOURCE_AUTO_POSITION=1, SOURCE_SSL=1, SOURCE_CONNECT_RETRY=5, SOURCE_RETRY_COUNT=0",
		relayHost, relayPorts[dbreplica.StreamReplication], dbreplica.User, password)
}

// passwordSQL tells a replica the password again. The threads that apply go on,
// which they could not while anything else about the primary is said.
func passwordSQL(password string) string {
	return fmt.Sprintf("STOP REPLICA IO_THREAD; CHANGE REPLICATION SOURCE TO SOURCE_PASSWORD='%s'; START REPLICA IO_THREAD", password)
}

// cloneSQL replaces all a new replica has by a copy of the primary. The server
// has to be writable for it, and ends itself when it has the copy; its next
// start makes it read-only again. One thread, because each has buffers of its
// own and the container has the primary's memory limit. The certificates of a
// clone of the owner's are for another server than this one's primary.
func cloneSQL(password string) string {
	port := relayPorts[dbreplica.StreamChecks]
	return fmt.Sprintf("SET GLOBAL super_read_only=OFF; SET GLOBAL clone_valid_donor_list='%s:%d'; "+
		"SET GLOBAL clone_autotune_concurrency=OFF; SET GLOBAL clone_max_concurrency=1; "+
		"SET GLOBAL clone_ssl_ca='', GLOBAL clone_ssl_cert='', GLOBAL clone_ssl_key=''; "+
		"CLONE INSTANCE FROM '%s'@'%s':%d IDENTIFIED BY '%s' REQUIRE SSL",
		relayHost, port, dbreplica.User, relayHost, port, password)
}
