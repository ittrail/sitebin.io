//go:build ee

// Package dbexec runs a statement or a tool inside a project's database
// container, signed in as the database's own superuser.
//
// The password never leaves the container. The command that runs there takes
// it from the container's environment (MYSQL_ROOT_PASSWORD or
// MYSQL_ROOT_PASSWORD_FILE; POSTGRES_USER, POSTGRES_PASSWORD and their _FILE
// forms), hands it to the tool in the tool's environment (MYSQL_PWD,
// PGPASSWORD) and never on a command line. Sitebin does not learn it, so it
// cannot log it. A password the customer changed inside the database, or one
// the image chose itself (MYSQL_RANDOM_ROOT_PASSWORD), is therefore
// ReasonAccessDenied.
//
// The customer controls the container, so everything it answers is hostile:
//   - output goes to the caller's writer and never past the caller's limit;
//   - the time is bounded twice, by the caller's context and by a timeout
//     inside the container, and Options.Idle ends a tool that says nothing;
//   - what a tool prints on stderr is read for its reason and dropped. An
//     Error holds a Reason, the exit code and the database's error number,
//     and no text of the container's.
//
// The tool ends when the caller stops listening: its standard input is held
// open for as long as the caller waits, and its end stops the tool. It is
// also the first process the kernel ends when the container runs out of
// memory, before the database.
//
// This package is NOT covered by the repository's MIT license; see ee/LICENSE.
package dbexec

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Kind is a database engine the catalogue runs.
type Kind string

// The kinds. A Kind is part of file names in backups, so it never changes.
const (
	MySQL    Kind = "mysql"
	Postgres Kind = "postgres"
)

// Cmd is one command an Engine runs in a container.
type Cmd struct {
	Argv []string
	// Stdin is what the command reads. The command's input stays open after
	// Stdin ended, until the command does.
	Stdin []byte
	// Stdout and Stderr get the command's output. An error of either ends the
	// call with that error.
	Stdout, Stderr io.Writer
}

// Engine runs a command in a running container and answers its exit code.
// When ctx ends, or a writer fails, it closes the command's input and output
// and returns the error at once; it does not wait for the command.
// containers.Client implements it.
type Engine interface {
	Exec(ctx context.Context, container string, c Cmd) (exit int, err error)
}

// DB is the database one container runs.
type DB struct {
	Engine    Engine
	Container string // id or name
	Kind      Kind
}

// Reason says why a call failed, in a word that may be shown to anyone and
// that file names may carry.
type Reason string

// The reasons.
const (
	// ReasonAccessDenied: the password in the container's environment is not
	// the superuser's.
	ReasonAccessDenied Reason = "access-denied"
	// ReasonUnreachable: the database does not answer on its socket, or the
	// container is not running.
	ReasonUnreachable Reason = "unreachable"
	// ReasonTimeout: the time was up, or the tool said nothing for too long.
	ReasonTimeout Reason = "timeout"
	// ReasonTooLarge: the output passed the caller's limit.
	ReasonTooLarge Reason = "too-large"
	// ReasonIncomplete: the tool said it was done, but its output does not end
	// as a complete one does.
	ReasonIncomplete Reason = "incomplete"
	// ReasonFailed: anything else, the database's own errors included.
	ReasonFailed Reason = "failed"
)

// Error is a call that failed. It never carries text from the container.
type Error struct {
	Reason Reason
	// Exit is the tool's exit code, or -1 when it did not end by itself.
	Exit int
	// Code is the database's error number (MySQL only), or 0.
	Code int
	// Err is Sitebin's own cause: the context's, the Engine's, the writer's.
	Err error
}

func (e *Error) Error() string {
	s := "database: " + string(e.Reason)
	if e.Exit >= 0 {
		s += fmt.Sprintf(" (exit %d)", e.Exit)
	}
	if e.Code != 0 {
		s += fmt.Sprintf(" (error %d)", e.Code)
	}
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *Error) Unwrap() error { return e.Err }

// ReasonOf is err's Reason; ReasonFailed for an error that is no Error, and
// "" for nil.
func ReasonOf(err error) Reason {
	if err == nil {
		return ""
	}
	var e *Error
	if errors.As(err, &e) {
		return e.Reason
	}
	return ReasonFailed
}

// Options bound a call.
type Options struct {
	// Timeout ends the tool; 0 is DefaultTimeout. The container enforces it
	// too, a little later, in case Sitebin is gone by then.
	Timeout time.Duration
	// Idle ends a tool that wrote nothing for that long; 0 never does.
	Idle time.Duration
	// MaxBytes is the most output taken; 0 is DefaultMaxBytes.
	MaxBytes int64
}

// The defaults, for a statement.
const (
	DefaultTimeout  = 30 * time.Second
	DefaultMaxBytes = 1 << 20
)

// MaxStatement is the longest statement Exec and Query take.
const MaxStatement = 256 << 10

// Tools and where the catalogue's images keep them. Absolute, so that a PATH
// the customer set changes nothing.
const (
	mysqlBin    = "/usr/bin/"
	postgresBin = "/usr/local/bin/"
)

// Tool runs one of the image's own tools (for example "mysqldump" or
// "pg_dumpall") with args, signed in as the superuser, and copies its output
// to out. For MySQL the arguments that name the socket and the user are set
// already, and no option file is read. It answers how many bytes out took.
func (d DB) Tool(ctx context.Context, tool string, args []string, out io.Writer, o Options) (int64, error) {
	argv, err := d.argv(tool, args)
	if err != nil {
		return 0, err
	}
	return d.run(ctx, argv, nil, out, o)
}

// Exec runs one or more statements and drops what they answer. The
// statements travel on the client's standard input, never on a command line,
// and nothing runs unless all of it arrived.
func (d DB) Exec(ctx context.Context, statements string, o Options) error {
	_, err := d.Query(ctx, statements, o)
	return err
}

// Query runs one or more statements and answers their rows, the column names
// first. MySQL's NULL is the string NULL, Postgres' is empty.
func (d DB) Query(ctx context.Context, statements string, o Options) ([][]string, error) {
	if statements == "" || len(statements) > MaxStatement || strings.ContainsRune(statements, 0) {
		return nil, &Error{Reason: ReasonFailed, Exit: -1, Err: fmt.Errorf("a statement has 1 to %d bytes and no NUL", MaxStatement)}
	}
	tool, args := "mysql", []string{"--batch", "--binary-mode", "--default-character-set=utf8mb4"}
	if d.Kind == Postgres {
		tool, args = "psql", []string{"-X", "-w", "-q", "--csv", "-v", "ON_ERROR_STOP=1", "-d", "postgres", "-f", "-"}
	}
	argv, err := d.argv(tool, args)
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if _, err := d.run(ctx, argv, []byte(statements), &buf, o); err != nil {
		return nil, err
	}
	if d.Kind == Postgres {
		r := csv.NewReader(&buf)
		r.FieldsPerRecord = -1
		rows, err := r.ReadAll()
		if err != nil {
			return nil, &Error{Reason: ReasonIncomplete, Exit: 0}
		}
		return rows, nil
	}
	return batchRows(buf.String()), nil
}

func (d DB) argv(tool string, args []string) ([]string, error) {
	if !toolRe.MatchString(tool) {
		return nil, &Error{Reason: ReasonFailed, Exit: -1, Err: fmt.Errorf("no tool %q", tool)}
	}
	switch d.Kind {
	case MySQL:
		// --no-defaults only counts as the first argument. The socket is the
		// image's; over it the superuser is root@localhost.
		return append([]string{mysqlBin + tool, "--no-defaults", "--socket=/var/run/mysqld/mysqld.sock", "--user=root"}, args...), nil
	case Postgres:
		return append([]string{postgresBin + tool}, args...), nil
	}
	return nil, &Error{Reason: ReasonFailed, Exit: -1, Err: fmt.Errorf("no database engine %q", d.Kind)}
}

var toolRe = regexp.MustCompile(`^[a-z][a-z0-9_]*$`)

// batchRows reads mysql --batch output: a row a line, a tab between columns,
// and \n, \t, \0 and \\ for those characters in a value.
func batchRows(s string) [][]string {
	var out [][]string
	unescape := strings.NewReplacer(`\n`, "\n", `\t`, "\t", `\0`, "\x00", `\\`, `\`)
	for line := range strings.Lines(s) {
		cols := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		for i := range cols {
			cols[i] = unescape.Replace(cols[i])
		}
		out = append(out, cols)
	}
	return out
}

// killAfter is what the container's own timeout waits after its TERM, and how
// much later than the caller's it is.
const killAfter = 5 * time.Second

// wrapper is what runs in the container, as `sh -c wrapper sh <kind>
// <seconds> <input bytes> <tool> <args...>`.
//
//   - Its oom_score_adj makes it, and the tool it starts, what the kernel
//     ends first when the container is out of memory.
//   - secret answers a variable, or what the file named by its _FILE form
//     holds, as the images' own entrypoints do.
//   - A statement is read whole before the tool starts: a client that ran a
//     statement cut off half-way would run another statement than was sent.
//   - The input then stays open while the caller listens. Its end ends the
//     tool, because the Engine does not end a command its caller left.
//   - Nothing the tool started outlives it: pg_dumpall runs a pg_dump per
//     database, and not every image's timeout ends more than the tool. The
//     Engine starts a command as the head of a session of its own, so left
//     finds all of it by that, whatever process groups there are.
const wrapper = `exec 3<&0 </dev/null
{ echo 1000 >/proc/$$/oom_score_adj; } 2>/dev/null
secret() {
  eval "v=\${$1-} f=\${$1_FILE-}"
  if [ -z "$v" ] && [ -n "$f" ]; then v=$(timeout 5 head -c 4096 "$f" 2>/dev/null); fi
  printf %s "$v"
}
case $1 in
mysql)
  MYSQL_PWD=$(secret MYSQL_ROOT_PASSWORD)
  export MYSQL_PWD ;;
postgres)
  PGUSER=$(secret POSTGRES_USER) PGPASSWORD=$(secret POSTGRES_PASSWORD)
  PGUSER=${PGUSER:-postgres}
  export PGUSER PGPASSWORD ;;
esac
unset MYSQL_ROOT_PASSWORD POSTGRES_PASSWORD
t=$2 n=$3
shift 3
if [ "$n" -gt 0 ]; then
  LC_ALL=C; export LC_ALL
  s=$(head -c "$n" <&3; printf x)
  [ "${#s}" -eq "$((n + 1))" ] || exit 97
  printf %s "${s%x}" | timeout -k 5 "$t" "$@" 3<&- &
else
  timeout -k 5 "$t" "$@" 3<&- &
fi
p=$!
( exec >/dev/null 2>&1; while read -r _; do :; done; kill "$p"; sleep 5; kill -9 "$p" ) <&3 3<&- &
w=$!
exec 3<&-
wait "$p"
rc=$?
{ kill "$w"; wait "$w"; } 2>/dev/null
left() {
  sig=$1 found=1 e=') '
  for f in /proc/[0-9]*/stat; do
    read -r l <"$f" || continue
    pid=${f#/proc/} pid=${pid%/stat}
    set -- ${l##*"$e"}
    [ "$4" = "$$" ] && [ "$pid" != "$$" ] && [ "$1" != Z ] || continue
    kill "-$sig" "$pid"
    found=0
  done
  return "$found"
}
i=0 sig=TERM
while left "$sig" 2>/dev/null; do
  i=$((i + 1))
  if [ "$i" -ge 20 ]; then sig=KILL; fi
  if [ "$i" -ge 40 ]; then break; fi
  sleep 0.1
done
exit "$rc"`

// Exit codes of the wrapper: timeout's own two, and an input that was cut.
const (
	exitTimeout = 124
	exitKilled  = 137
	exitCut     = 97
)

// maxStderr is how much of a tool's stderr is read for its reason. The rest
// is dropped, not an error: a tool may warn as often as it likes.
const maxStderr = 16 << 10

func (d DB) run(ctx context.Context, argv []string, stdin []byte, out io.Writer, o Options) (int64, error) {
	if o.Timeout <= 0 {
		o.Timeout = DefaultTimeout
	}
	if o.MaxBytes <= 0 {
		o.MaxBytes = DefaultMaxBytes
	}
	ctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	cctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)

	lw := &limited{w: out, left: o.MaxBytes}
	if o.Idle > 0 {
		t := time.AfterFunc(o.Idle, func() { stop(errIdle) })
		defer t.Stop()
		lw.wrote = func() { t.Reset(o.Idle) }
	}
	stderr := &head{max: maxStderr}
	inside := int((o.Timeout+killAfter)/time.Second) + 1
	cmd := append([]string{"sh", "-c", wrapper, "sh", string(d.Kind), strconv.Itoa(inside), strconv.Itoa(len(stdin))}, argv...)
	exit, err := d.Engine.Exec(cctx, d.Container, Cmd{Argv: cmd, Stdin: stdin, Stdout: lw, Stderr: stderr})
	if err == nil && exit == 0 {
		return lw.n, nil
	}
	return lw.n, failure(cctx, exit, err, lw, stderr.String())
}

var errIdle = errors.New("the tool wrote nothing for too long")

// failure is what went wrong, from Sitebin's side first: the limits it set,
// then the Engine, then what the tool said.
func failure(ctx context.Context, exit int, err error, out *limited, stderr string) error {
	switch {
	case out.over:
		return &Error{Reason: ReasonTooLarge, Exit: -1}
	case out.err != nil:
		return &Error{Reason: ReasonFailed, Exit: -1, Err: out.err}
	case ctx.Err() != nil:
		cause := context.Cause(ctx)
		if errors.Is(cause, errIdle) || errors.Is(cause, context.DeadlineExceeded) {
			return &Error{Reason: ReasonTimeout, Exit: -1, Err: cause}
		}
		return &Error{Reason: ReasonFailed, Exit: -1, Err: cause}
	case errors.Is(err, ErrNotRunning):
		return &Error{Reason: ReasonUnreachable, Exit: -1, Err: err}
	case err != nil:
		return &Error{Reason: ReasonFailed, Exit: -1, Err: err}
	}
	e := &Error{Reason: ReasonFailed, Exit: exit}
	switch exit {
	case exitTimeout, exitKilled:
		// 137 is timeout's KILL, and the kernel's for want of memory.
		if exit == exitTimeout {
			e.Reason = ReasonTimeout
		}
		return e
	case exitCut:
		e.Reason = ReasonIncomplete
		return e
	}
	if m := mysqlErrRe.FindStringSubmatch(stderr); m != nil {
		e.Code, _ = strconv.Atoi(m[1])
	}
	switch {
	case e.Code == 1045 || e.Code == 1698 || strings.Contains(stderr, "password authentication failed") ||
		strings.Contains(stderr, "no password supplied") || strings.Contains(stderr, "no pg_hba.conf entry"):
		e.Reason = ReasonAccessDenied
	case e.Code == 2002 || e.Code == 2003 || e.Code == 1053 || strings.Contains(stderr, "connection to server on socket"):
		e.Reason = ReasonUnreachable
	}
	return e
}

// ErrNotRunning is what an Engine's error wraps when the container is not
// there or not running.
var ErrNotRunning = errors.New("the container is not running")

// mysqlErrRe is the error number in "ERROR 1045 (28000)" and in
// "mysqldump: Got error: 1045:".
var mysqlErrRe = regexp.MustCompile(`(?i)\berror:? (\d{4,5})\b`)

// limited hands w at most left bytes and fails past them.
type limited struct {
	w     io.Writer
	left  int64
	n     int64
	over  bool
	err   error
	wrote func()
}

func (l *limited) Write(p []byte) (int, error) {
	if int64(len(p)) > l.left {
		l.over = true
		return 0, &Error{Reason: ReasonTooLarge, Exit: -1}
	}
	n, err := l.w.Write(p)
	l.left -= int64(n)
	l.n += int64(n)
	if err != nil {
		l.err = err
		return n, err
	}
	if l.wrote != nil {
		l.wrote()
	}
	return n, nil
}

// head keeps the first max bytes written to it and takes the rest without
// keeping it.
type head struct {
	max int
	mu  sync.Mutex
	b   []byte
}

func (h *head) Write(p []byte) (int, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if room := h.max - len(h.b); room > 0 {
		h.b = append(h.b, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

func (h *head) String() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return string(h.b)
}
