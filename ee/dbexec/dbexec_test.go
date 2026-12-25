//go:build ee

package dbexec

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeEngine answers every command with what the test says, and keeps it.
type fakeEngine struct {
	exit   int
	err    error
	stdout []string // written one by one
	stderr string
	pause  time.Duration // before each write
	got    []Cmd
}

func (f *fakeEngine) Exec(ctx context.Context, _ string, c Cmd) (int, error) {
	f.got = append(f.got, c)
	io.WriteString(c.Stderr, f.stderr)
	for _, s := range f.stdout {
		select {
		case <-ctx.Done():
			return -1, ctx.Err()
		case <-time.After(f.pause):
		}
		if _, err := io.WriteString(c.Stdout, s); err != nil {
			return -1, err
		}
	}
	return f.exit, f.err
}

func db(e Engine, k Kind) DB { return DB{Engine: e, Container: "c1", Kind: k} }

// lines are rows as one string each.
func lines(rows [][]string) string {
	var out []string
	for _, r := range rows {
		out = append(out, strings.Join(r, "|"))
	}
	return strings.Join(out, "\n")
}

func TestQueryReadsRows(t *testing.T) {
	for _, c := range []struct {
		kind Kind
		out  string
		want string
	}{
		{MySQL, "id\tname\n1\ta\\tb\\\\n\n2\tNULL\n", "id|name\n1|a\tb\\n\n2|NULL"},
		{Postgres, "id,name\n1,\"a,b\"\n2,\n", "id|name\n1|a,b\n2|"},
	} {
		e := &fakeEngine{stdout: []string{c.out}}
		rows, err := db(e, c.kind).Query(context.Background(), "SELECT 1", Options{})
		if err != nil {
			t.Fatalf("%s: %v", c.kind, err)
		}
		if got := lines(rows); got != c.want {
			t.Errorf("%s: rows = %q, want %q", c.kind, got, c.want)
		}
		if !bytes.Equal(e.got[0].Stdin, []byte("SELECT 1")) {
			t.Errorf("%s: the statement did not travel on the input: %q", c.kind, e.got[0].Stdin)
		}
	}
}

// A statement can hold a password (ALTER USER … IDENTIFIED BY), and a command
// line is readable by every process of the container.
func TestStatementIsNeverOnTheCommandLine(t *testing.T) {
	for _, k := range []Kind{MySQL, Postgres} {
		e := &fakeEngine{}
		if err := db(e, k).Exec(context.Background(), "ALTER USER x IDENTIFIED BY 'hunter2'", Options{}); err != nil {
			t.Fatal(err)
		}
		if argv := strings.Join(e.got[0].Argv, " "); strings.Contains(argv, "hunter2") {
			t.Errorf("%s: the statement is on the command line: %s", k, argv)
		}
	}
}

func TestRefusesWhatItCannotRun(t *testing.T) {
	e := &fakeEngine{}
	for name, err := range map[string]error{
		"empty":    db(e, MySQL).Exec(context.Background(), "", Options{}),
		"nul":      db(e, MySQL).Exec(context.Background(), "SELECT '\x00'", Options{}),
		"too long": db(e, MySQL).Exec(context.Background(), strings.Repeat("x", MaxStatement+1), Options{}),
		"kind":     db(e, "oracle").Exec(context.Background(), "SELECT 1", Options{}),
		"tool": func() error {
			_, err := db(e, MySQL).Tool(context.Background(), "../../bin/sh", nil, io.Discard, Options{})
			return err
		}(),
	} {
		if err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	if len(e.got) != 0 {
		t.Errorf("%d command(s) ran", len(e.got))
	}
}

func TestReasons(t *testing.T) {
	big := errors.New("disk full")
	for name, c := range map[string]struct {
		kind   Kind
		engine *fakeEngine
		out    io.Writer
		o      Options
		reason Reason
		code   int
		cause  error
	}{
		"mysql changed password": {kind: MySQL, engine: &fakeEngine{exit: 2, stderr: "mysqldump: Got error: 1045: Access denied for user 'root'@'localhost' (using password: YES) when trying to connect\n"}, reason: ReasonAccessDenied, code: 1045},
		"mysql client":           {kind: MySQL, engine: &fakeEngine{exit: 1, stderr: "ERROR 1045 (28000): Access denied for user 'root'@'localhost'\n"}, reason: ReasonAccessDenied, code: 1045},
		"mysql down":             {kind: MySQL, engine: &fakeEngine{exit: 2, stderr: "mysqldump: Got error: 2002: Can't connect to local MySQL server through socket"}, reason: ReasonUnreachable, code: 2002},
		"mysql table changed":    {kind: MySQL, engine: &fakeEngine{exit: 3, stderr: "mysqldump: Error 1412: Table definition has changed, please retry transaction when dumping table"}, reason: ReasonFailed, code: 1412},
		"postgres password":      {kind: Postgres, engine: &fakeEngine{exit: 1, stderr: `psql: error: connection to server on socket "/var/run/postgresql/.s.PGSQL.5432" failed: FATAL:  password authentication failed for user "postgres"`}, reason: ReasonAccessDenied},
		"postgres down":          {kind: Postgres, engine: &fakeEngine{exit: 2, stderr: `psql: error: connection to server on socket "/var/run/postgresql/.s.PGSQL.5432" failed: No such file or directory`}, reason: ReasonUnreachable},
		"no container":           {kind: MySQL, engine: &fakeEngine{exit: -1, err: ErrNotRunning}, reason: ReasonUnreachable, cause: ErrNotRunning},
		"engine":                 {kind: MySQL, engine: &fakeEngine{exit: -1, err: big}, reason: ReasonFailed, cause: big},
		"inside timeout":         {kind: MySQL, engine: &fakeEngine{exit: 124}, reason: ReasonTimeout},
		"killed":                 {kind: MySQL, engine: &fakeEngine{exit: 137}, reason: ReasonFailed},
		"cut statement":          {kind: MySQL, engine: &fakeEngine{exit: 97}, reason: ReasonIncomplete},
		"too much output":        {kind: MySQL, engine: &fakeEngine{stdout: []string{"12345", "67890"}}, o: Options{MaxBytes: 9}, reason: ReasonTooLarge},
		"writer":                 {kind: MySQL, engine: &fakeEngine{stdout: []string{"12345"}}, out: failing{big}, reason: ReasonFailed, cause: big},
		"slow":                   {kind: MySQL, engine: &fakeEngine{stdout: []string{"1"}, pause: time.Minute}, o: Options{Timeout: 20 * time.Millisecond}, reason: ReasonTimeout},
		"silent":                 {kind: MySQL, engine: &fakeEngine{stdout: []string{"1"}, pause: time.Minute}, o: Options{Timeout: time.Minute, Idle: 20 * time.Millisecond}, reason: ReasonTimeout},
	} {
		t.Run(name, func(t *testing.T) {
			out := c.out
			if out == nil {
				out = io.Discard
			}
			_, err := db(c.engine, c.kind).Tool(context.Background(), "tool", nil, out, c.o)
			var e *Error
			if !errors.As(err, &e) {
				t.Fatalf("err = %v, want an *Error", err)
			}
			if e.Reason != c.reason || e.Code != c.code || ReasonOf(err) != c.reason {
				t.Errorf("got %+v, want reason %s code %d", e, c.reason, c.code)
			}
			if c.cause != nil && !errors.Is(err, c.cause) {
				t.Errorf("%v does not wrap %v", err, c.cause)
			}
		})
	}
}

type failing struct{ err error }

func (f failing) Write([]byte) (int, error) { return 0, f.err }

// What a container prints can be anything, a password included.
func TestErrorCarriesNoTextOfTheContainer(t *testing.T) {
	e := &fakeEngine{exit: 1, stderr: "ERROR 1045 (28000): my password is hunter2\n" + strings.Repeat("x", 1<<20)}
	_, err := db(e, MySQL).Tool(context.Background(), "mysqldump", nil, io.Discard, Options{})
	if err == nil || strings.Contains(err.Error(), "hunter2") || len(err.Error()) > 200 {
		t.Errorf("err = %v", err)
	}
}

// Output keeps a tool alive: Idle counts from the last byte, not the first.
func TestIdleCountsFromTheLastOutput(t *testing.T) {
	e := &fakeEngine{stdout: []string{"a", "b", "c", "d", "e"}, pause: 60 * time.Millisecond}
	var out bytes.Buffer
	n, err := db(e, MySQL).Tool(context.Background(), "mysqldump", nil, &out, Options{Timeout: time.Minute, Idle: 200 * time.Millisecond})
	if err != nil || n != 5 || out.String() != "abcde" {
		t.Errorf("n = %d, out = %q, err = %v", n, out.String(), err)
	}
}

func TestDumpMustEndAsACompleteOne(t *testing.T) {
	for _, c := range []struct {
		name   string
		kind   Kind
		out    []string
		reason Reason
	}{
		{"mysql", MySQL, []string{"-- MySQL dump\n", strings.Repeat("INSERT;\n", 500), "\n-- Dump completed\n"}, ""},
		{"mysql cut", MySQL, []string{"-- MySQL dump\n", "INSERT INTO t VALUES (1"}, ReasonIncomplete},
		{"mysql ends early", MySQL, []string{"\n-- Dump completed\n", strings.Repeat("x", 2*trailerWindow)}, ReasonIncomplete},
		{"postgres", Postgres, []string{"--\n", "\n--\n-- PostgreSQL database cluster dump complete\n--\n\n"}, ""},
		{"postgres cut", Postgres, []string{"--\n-- PostgreSQL database cluster dump\n--\n"}, ReasonIncomplete},
	} {
		var out bytes.Buffer
		n, err := db(&fakeEngine{stdout: c.out}, c.kind).Dump(context.Background(), &out, Options{MaxBytes: 1 << 20})
		if ReasonOf(err) != c.reason {
			t.Errorf("%s: err = %v, want reason %q", c.name, err, c.reason)
		}
		if err == nil && (out.String() != strings.Join(c.out, "") || n != int64(out.Len())) {
			t.Errorf("%s: %d bytes, %q", c.name, n, out.String())
		}
	}
}

func TestTailKeepsTheEnd(t *testing.T) {
	all := strings.Repeat("0123456789", 30)
	for _, step := range []int{1, 7, 64, 300} {
		w := &tail{max: 64}
		for s := all; s != ""; {
			n := min(step, len(s))
			w.Write([]byte(s[:n]))
			s = s[n:]
		}
		if got, want := string(w.b), all[len(all)-64:]; got != want {
			t.Errorf("step %d: %q, want %q", step, got, want)
		}
	}
}

// shellEngine runs the wrapper for real, in this machine's shell, with the
// tool replaced by a script and an environment as a container has it.
type shellEngine struct {
	tool   string // a shell script
	env    []string
	hangUp time.Duration // close the input after that long, as a caller that left
	cut    int           // bytes of the statement that arrive; 0 for all
}

func (s *shellEngine) Exec(ctx context.Context, _ string, c Cmd) (int, error) {
	argv := append([]string{}, c.Argv...)
	// sh -c wrapper sh kind seconds bytes tool args...
	argv[7] = s.tool
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Env = append([]string{"PATH=" + os.Getenv("PATH")}, s.env...)
	cmd.Stdout, cmd.Stderr = c.Stdout, c.Stderr
	ownSession(cmd)
	in, err := cmd.StdinPipe()
	if err != nil {
		return -1, err
	}
	if err := cmd.Start(); err != nil {
		return -1, err
	}
	b := c.Stdin
	if s.cut > 0 {
		b = b[:s.cut]
	}
	go func() {
		in.Write(b)
		if s.cut > 0 {
			in.Close()
		}
	}()
	if s.hangUp > 0 {
		time.AfterFunc(s.hangUp, func() { in.Close() })
	}
	err = cmd.Wait()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode(), nil
	}
	return 0, err
}

func script(t *testing.T, body string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the wrapper runs in a Linux container")
	}
	p := filepath.Join(t.TempDir(), "tool")
	if err := os.WriteFile(p, []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWrapperSignsInFromTheEnvironment(t *testing.T) {
	secret := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secret, []byte("from file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tool := script(t, `printf '%s|' "${MYSQL_PWD-}" "${PGUSER-}" "${PGPASSWORD-}" "${MYSQL_ROOT_PASSWORD-gone}" "$#" "$1"`)
	for _, c := range []struct {
		kind Kind
		env  []string
		want string
	}{
		{MySQL, []string{`MYSQL_ROOT_PASSWORD=a 'b" $c`}, `a 'b" $c|||gone|4|--no-defaults|`},
		{MySQL, []string{"MYSQL_ROOT_PASSWORD_FILE=" + secret}, `from file|||gone|4|--no-defaults|`},
		{MySQL, []string{"MYSQL_RANDOM_ROOT_PASSWORD=yes"}, `|||gone|4|--no-defaults|`},
		{Postgres, []string{"POSTGRES_PASSWORD=p"}, `|postgres|p|gone|1|--x|`},
		{Postgres, []string{"POSTGRES_USER=app", "POSTGRES_PASSWORD_FILE=" + secret}, `|app|from file|gone|1|--x|`},
	} {
		var out bytes.Buffer
		if _, err := db(&shellEngine{tool: tool, env: c.env}, c.kind).Tool(context.Background(), "tool", []string{"--x"}, &out, Options{}); err != nil {
			t.Errorf("%v: %v", c.env, err)
		}
		if out.String() != c.want {
			t.Errorf("%v: %q, want %q", c.env, out.String(), c.want)
		}
	}
}

func TestWrapperHandsOverTheWholeStatement(t *testing.T) {
	tool := script(t, `cat; echo end`)
	sql := "SELECT 'a\\n%s ü';\nSELECT 2;\n\n"
	var out bytes.Buffer
	d := db(&shellEngine{tool: tool}, MySQL)
	argv, _ := d.argv("mysql", nil)
	if _, err := d.run(context.Background(), argv, []byte(sql), &out, Options{}); err != nil {
		t.Fatal(err)
	}
	if out.String() != sql+"end\n" {
		t.Errorf("the tool read %q", out.String())
	}
}

// A client runs what it has read when its input ends, so half a statement
// would run as another one.
func TestWrapperRunsNothingOfACutStatement(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	tool := script(t, `touch `+ran)
	err := db(&shellEngine{tool: tool, cut: 13}, MySQL).Exec(context.Background(), "DELETE FROM t WHERE id = 1", Options{})
	if ReasonOf(err) != ReasonIncomplete {
		t.Errorf("err = %v", err)
	}
	if _, err := os.Stat(ran); err == nil {
		t.Error("the tool ran")
	}
}

func TestWrapperEndsTheToolWhenTheCallerLeaves(t *testing.T) {
	tool := script(t, `trap 'echo stopped; exit 9' TERM
echo started
sleep 30 & wait $!`)
	start := time.Now()
	var out bytes.Buffer
	_, err := db(&shellEngine{tool: tool, hangUp: 300 * time.Millisecond}, MySQL).Tool(context.Background(), "mysqldump", nil, &out, Options{Timeout: 25 * time.Second})
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("the tool ran on for %v", d)
	}
	if err == nil || !strings.HasPrefix(out.String(), "started\n") {
		t.Errorf("out = %q, err = %v", out.String(), err)
	}
}

// pg_dumpall runs a pg_dump per database. Not every image's timeout ends what
// the tool started, and the Engine ends nothing.
func TestWrapperEndsWhatTheToolStarted(t *testing.T) {
	for name, c := range map[string]struct {
		tool   string
		hangUp time.Duration
	}{
		"the caller leaves":    {`sleep 14 & echo $! >PID; sleep 14`, 300 * time.Millisecond},
		"a tool that stays on": {`trap '' TERM; sleep 14 & echo $! >PID; sleep 14; sleep 14`, 300 * time.Millisecond},
		"the tool ends":        {`sleep 14 & echo $! >PID; echo rows`, 0},
		"the tool fails":       {`sleep 14 & echo $! >PID; exit 3`, 0},
	} {
		t.Run(name, func(t *testing.T) {
			pid := filepath.Join(t.TempDir(), "pid")
			tool := script(t, strings.ReplaceAll(c.tool, "PID", pid))
			start := time.Now()
			db(&shellEngine{tool: tool, hangUp: c.hangUp}, Postgres).Tool(context.Background(), "pg_dumpall", nil, io.Discard, Options{Timeout: 25 * time.Second})
			if d := time.Since(start); d > 12*time.Second {
				t.Errorf("it took %v", d)
			}
			b, err := os.ReadFile(pid)
			if err != nil {
				t.Fatal(err)
			}
			stat := "/proc/" + strings.TrimSpace(string(b)) + "/stat"
			for end := time.Now().Add(time.Second); ; time.Sleep(20 * time.Millisecond) {
				b, err := os.ReadFile(stat)
				if err != nil || bytes.Contains(b, []byte(") Z ")) {
					return // gone, or dead and only not collected yet
				}
				if time.Now().After(end) {
					t.Fatalf("a process the tool started runs on: %s", b)
				}
			}
		})
	}
}

func TestWrapperReportsTheToolsExitCode(t *testing.T) {
	var out bytes.Buffer
	_, err := db(&shellEngine{tool: script(t, `echo "ERROR 1290 (HY000): x" >&2; exit 5`)}, MySQL).Tool(context.Background(), "mysqldump", nil, &out, Options{})
	want := &Error{Reason: ReasonFailed, Exit: 5, Code: 1290}
	var e *Error
	if !errors.As(err, &e) || !reflect.DeepEqual(e, want) {
		t.Errorf("err = %+v, want %+v", err, want)
	}
}
