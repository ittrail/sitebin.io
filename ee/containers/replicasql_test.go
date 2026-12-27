//go:build ee

package containers

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/ee/dbexec"
)

const replicaPassword = "Sb1-x9_fbS9of45Wp2_4FShsAS2INkQ5"

// clientEngine is an Engine whose container runs run.
type clientEngine struct {
	run func(ctx context.Context, c dbexec.Cmd) (int, error)
	got []dbexec.Cmd
	in  string // the container of the last call
}

func (e *clientEngine) Exec(ctx context.Context, container string, c dbexec.Cmd) (int, error) {
	e.got, e.in = append(e.got, c), container
	if e.run == nil {
		return answers("")(ctx, c)
	}
	return e.run(ctx, c)
}

// answers is a client that prints rows and ends as it should.
func answers(rows string) func(context.Context, dbexec.Cmd) (int, error) {
	return says(rows+clientDone+"\n", "", 0)
}

// says is a client that prints stdout and stderr and ends with exit.
func says(stdout, stderr string, exit int) func(context.Context, dbexec.Cmd) (int, error) {
	return func(_ context.Context, c dbexec.Cmd) (int, error) {
		if _, err := io.WriteString(c.Stderr, stderr); err != nil {
			return -1, err
		}
		if _, err := io.WriteString(c.Stdout, stdout); err != nil {
			return -1, err
		}
		return exit, nil
	}
}

// inFolder is mysqlClient with the programs of bin in the place of the image's.
func inFolder(script, bin string) string {
	return strings.ReplaceAll(script, "/usr/bin/", bin+"/")
}

// programs makes a folder with the shell script mysql and the machine's own
// timeout.
func programs(t *testing.T, mysql string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the script is for the container's sh")
	}
	bin := t.TempDir()
	timeout, err := exec.LookPath("timeout")
	if err != nil {
		t.Skip("no timeout")
	}
	if _, err := os.Stat("/bin/sh"); err != nil {
		t.Skip("no sh")
	}
	for name, text := range map[string]string{"mysql": mysql, "timeout": "exec " + timeout + ` "$@"` + "\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\n"+text), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return bin
}

func replicaClient(e *clientEngine) replicaSQL {
	return replicaSQL{eng: e, container: "sb-r", password: replicaPassword}
}

// The Engine keeps a command's input open after the last byte, so a script
// that reads to the end of it would wait for ever.
func TestTheScriptReadsTwoLinesAndNoMore(t *testing.T) {
	bin := programs(t, "printf 'arg %s\\n' \"$@\"\nprintf 'password %s\\n' \"$MYSQL_PWD\"\nprintf 'input '\ncat\n")
	for _, c := range []struct {
		remote bool
		where  string
	}{
		{false, "arg --socket=/var/run/mysqld/mysqld.sock\n"},
		{true, "arg --host=sitebin-source\narg --port=3307\narg --ssl-mode=REQUIRED\n"},
	} {
		in, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		defer w.Close()
		const statement = `SELECT 'a\n%s  b' ; `
		e := &clientEngine{run: func(ctx context.Context, c dbexec.Cmd) (int, error) {
			if _, err := w.Write(append(c.Stdin, "a third line\n"...)); err != nil {
				return -1, err
			}
			c.Argv[2] = inFolder(c.Argv[2], bin)
			cmd := exec.CommandContext(ctx, c.Argv[0], c.Argv[1:]...)
			cmd.Stdin, cmd.Stdout, cmd.Stderr = in, c.Stdout, c.Stderr
			err := cmd.Run() // while w is open
			if cmd.ProcessState == nil {
				return -1, err
			}
			return cmd.ProcessState.ExitCode(), ctx.Err()
		}}
		rows, err := replicaClient(e).query(t.Context(), c.remote, statement)
		if err != nil {
			t.Fatal(err)
		}
		got := ""
		for _, r := range rows {
			got += strings.Join(r, "\t") + "\n"
		}
		want := "arg --no-defaults\narg --batch\narg --skip-column-names\narg --binary-mode\narg --connect-timeout=5\narg --user=sitebin_replica\n" +
			c.where + "password " + replicaPassword + "\ninput " + `SELECT 'a` + "\n" + `%s  b' ; ` + "\n"
		if got != want {
			t.Errorf("remote %v: mysql got\n%s\nwant\n%s", c.remote, got, want)
		}
		w.Close()
		rest, err := io.ReadAll(in)
		if err != nil || string(rest) != "a third line\n" {
			t.Errorf("remote %v: left of the input: %q, %v", c.remote, rest, err)
		}
	}
}

// Without both lines there is no statement to run.
func TestTheScriptRunsNothingWhenTheInputIsCut(t *testing.T) {
	ran := filepath.Join(t.TempDir(), "ran")
	bin := programs(t, ": >'"+ran+"'\n")
	for _, in := range []string{"", "password", "password\n", "password\nDROP DATABASE a"} {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", inFolder(mysqlClient, bin), "sh", "30")
		cmd.Stdin = strings.NewReader(in)
		cmd.Run()
		if code := cmd.ProcessState.ExitCode(); code != 97 {
			t.Errorf("%q: exit %d", in, code)
		}
	}
	if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("mysql ran: %v", err)
	}
}

// Only a client that ended well says so, and how one ended is not lost.
func TestTheScriptSaysThatTheAnswerIsWhole(t *testing.T) {
	// The catalogue's MySQL image has the timeout of coreutils. BusyBox's,
	// where the image build runs the tests, ends as the program it stopped
	// did: by SIGTERM.
	timedOut := clientTimedOut
	if said, _ := exec.Command("timeout", "--version").CombinedOutput(); !strings.Contains(string(said), "coreutils") {
		timedOut = 128 + int(syscall.SIGTERM)
	}
	for _, c := range []struct {
		mysql, seconds, out string
		exit                int
	}{
		{"echo a row", "30", "a row\n" + clientDone + "\n", 0},
		{"echo a row; exit 1", "30", "a row\n", 1},
		{"echo a row; kill -9 $$", "30", "a row\n", 137},
		{"echo a row; exec sleep 60", "0.2", "a row\n", timedOut},
	} {
		cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", inFolder(mysqlClient, programs(t, c.mysql+"\n")), "sh", c.seconds)
		cmd.Stdin = strings.NewReader("password\nSELECT 1\n")
		out, err := cmd.Output()
		if cmd.ProcessState == nil {
			t.Fatal(err)
		}
		if code := cmd.ProcessState.ExitCode(); string(out) != c.out || code != c.exit {
			t.Errorf("%s: it prints %q and ends with %d, want %q and %d", c.mysql, out, code, c.out, c.exit)
		}
	}
}

// A shorter set of transactions would be another statement about a database.
func TestAnAnswerThatWasCutIsAnError(t *testing.T) {
	for _, out := range []string{"", "a\nb\n", "a\nb", "a\nb\n" + clientDone, "a\nb" + clientDone + "\n", clientDone + "\na\n"} {
		rows, err := replicaClient(&clientEngine{run: says(out, "", 0)}).query(t.Context(), false, "SELECT 1")
		if !errors.Is(err, errCutAnswer) || rows != nil {
			t.Errorf("%q: rows %q, %v", out, rows, err)
		}
	}
}

// The project's own folders may be anywhere in the container, and the first
// program of that name would get the password.
func TestTheClientsProgramsAreTheImages(t *testing.T) {
	e := &clientEngine{}
	if _, err := replicaClient(e).query(t.Context(), false, "SELECT 1"); err != nil {
		t.Fatal(err)
	}
	if e.got[0].Argv[0] != "/bin/sh" {
		t.Errorf("the shell is %q", e.got[0].Argv[0])
	}
	for _, p := range []string{"mysql ", "timeout "} {
		if n := strings.Count(mysqlClient, p); n != 1 || !strings.Contains(mysqlClient, " /usr/bin/"+p) {
			t.Errorf("%s is not the image's in %q", p, mysqlClient)
		}
	}
}

func TestThePasswordIsNotInArguments(t *testing.T) {
	statement := sourceSQL(replicaPassword)
	for _, remote := range []bool{false, true} {
		e := &clientEngine{}
		if _, err := replicaClient(e).query(t.Context(), remote, statement); err != nil {
			t.Fatal(err)
		}
		if e.in != "sb-r" || len(e.got) != 1 {
			t.Fatalf("%d commands, the last in %q", len(e.got), e.in)
		}
		for _, a := range e.got[0].Argv {
			if strings.Contains(a, replicaPassword) || strings.Contains(a, "SOURCE_") {
				t.Errorf("remote %v: an argument has the statement or its password", remote)
			}
		}
		if got := string(e.got[0].Stdin); got != replicaPassword+"\n"+statement+"\n" {
			t.Errorf("remote %v: the input is not the password and the statement", remote)
		}
	}
}

// mysql prints the statement it failed at.
func TestAnErrorIsMySQLsNumberAndNoText(t *testing.T) {
	statement := cloneSQL(replicaPassword)
	for _, c := range []struct {
		name, stderr string
		exit         int
		want         error
		text         string
	}{
		{"the server's", "ERROR 3707 (HY000) at line 1: Restart server failed near '" + statement + "'\n", 1, sqlError{3707}, "MySQL error 3707"},
		{"the client's", "mysql: [Warning] a word before\nERROR 2003 (HY000): Can't connect " + replicaPassword + "\n", 1, sqlError{2003}, "MySQL error 2003"},
		{"without a number", replicaPassword + " ERROR 1234\n", 1, sqlError{}, "MySQL's client failed and gave no error number"},
		{"an input that was cut", "", 97, sqlError{}, "MySQL's client failed and gave no error number"},
		{"the time was up in the container", replicaPassword, 124, context.DeadlineExceeded, ""},
	} {
		_, err := replicaClient(&clientEngine{run: says("a row "+replicaPassword+"\n", c.stderr, c.exit)}).query(t.Context(), true, statement)
		if !errors.Is(err, c.want) {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if c.text != "" && err.Error() != c.text {
			t.Errorf("%s: the error says %q", c.name, err)
		}
		if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), replicaPassword) {
			t.Errorf("%s: the error has the password", c.name)
		}
	}
	// timeout kills a client that does not end when it should. Before that, it
	// was the kernel, for want of memory.
	for deadline, want := range map[time.Duration]error{-time.Second: context.DeadlineExceeded, time.Hour: sqlError{}} {
		ctx, cancel := context.WithTimeout(t.Context(), deadline)
		_, err := replicaClient(&clientEngine{run: says("", "", 137)}).query(ctx, true, statement)
		if cancel(); !errors.Is(err, want) {
			t.Errorf("killed %s before the time was up: %v, want %v", deadline, err, want)
		}
	}
	gone := errors.New("no such container")
	_, err := replicaClient(&clientEngine{run: func(context.Context, dbexec.Cmd) (int, error) { return -1, gone }}).query(t.Context(), false, statement)
	if !errors.Is(err, gone) || strings.Contains(err.Error(), replicaPassword) {
		t.Errorf("the Engine's error: %v", err)
	}
}

func TestAClientPrintsWithoutItsPassword(t *testing.T) {
	q := replicaClient(nil)
	for _, f := range []string{"%v", "%+v", "%s", "%#v"} {
		if s := fmt.Sprintf(f, q); strings.Contains(s, replicaPassword) || !strings.Contains(s, "sb-r") {
			t.Errorf("%s prints %d characters, with the password or without the container", f, len(s))
		}
	}
}

// A set of transactions has a line for each server, and its row stays one.
func TestAGTIDSetOverSeveralLines(t *testing.T) {
	out := `3e11fa47-71ca-11e1-9e33-c80aa9429562:1-23,\n4c1f6a32-0b5d-11ef-8f43-0242ac120002:1-7` + "\t" + `a\\n\tb` + "\n" + "second\tNULL\n"
	rows, err := replicaClient(&clientEngine{run: answers(out)}).query(t.Context(), false, "SELECT @@gtid_executed, 1")
	want := [][]string{
		{"3e11fa47-71ca-11e1-9e33-c80aa9429562:1-23,\n4c1f6a32-0b5d-11ef-8f43-0242ac120002:1-7", "a\\n\tb"},
		{"second", "NULL"},
	}
	if err != nil || !reflect.DeepEqual(rows, want) {
		t.Errorf("rows %q, %v", rows, err)
	}
	if rows, err := replicaClient(&clientEngine{}).query(t.Context(), false, "START REPLICA"); err != nil || len(rows) != 0 {
		t.Errorf("a statement without an answer: %q, %v", rows, err)
	}
}

func TestAStatementWithALineBreakIsRefused(t *testing.T) {
	for name, c := range map[string]struct{ password, statement string }{
		"a line break":               {replicaPassword, "SELECT 1;\nDROP DATABASE a"},
		"a NUL":                      {replicaPassword, "SELECT 1\x00"},
		"nothing":                    {replicaPassword, ""},
		"too long":                   {replicaPassword, strings.Repeat("a", dbexec.MaxStatement+1)},
		"no password":                {"", "SELECT 1"},
		"a password with two lines":  {"Sb1-\nSELECT 2", "SELECT 1"},
		"a password with a NUL byte": {"Sb1-\x00", "SELECT 1"},
	} {
		e := &clientEngine{}
		_, err := replicaSQL{eng: e, container: "sb-r", password: c.password}.query(t.Context(), false, c.statement)
		if err == nil || len(e.got) != 0 {
			t.Errorf("%s: err %v, %d commands", name, err, len(e.got))
		}
		if err != nil && (strings.Contains(err.Error(), "SELECT") || strings.Contains(err.Error(), "Sb1-")) {
			t.Errorf("%s: the error has what was refused: %v", name, err)
		}
	}
}

func TestEveryStatementHasADeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) { // whose clock stands still
		var left time.Duration
		e := &clientEngine{run: func(ctx context.Context, c dbexec.Cmd) (int, error) {
			d, ok := ctx.Deadline()
			if !ok {
				t.Fatal("no deadline")
			}
			left = time.Until(d)
			return answers("")(ctx, c)
		}}
		// The first copy of a database can take hours.
		long, cancel := context.WithTimeout(t.Context(), 5*time.Hour)
		defer cancel()
		for _, c := range []struct {
			ctx  context.Context
			left time.Duration
			// The container ends the client a little later than the caller
			// stops waiting: the Engine would leave it running.
			seconds string
		}{{t.Context(), dbexec.DefaultTimeout, "35"}, {long, 5 * time.Hour, "18005"}} {
			if _, err := replicaClient(e).query(c.ctx, false, "SELECT 1"); err != nil {
				t.Fatal(err)
			}
			if got := e.got[len(e.got)-1].Argv[4]; left != c.left || got != c.seconds {
				t.Errorf("%s for the call and %s s in the container, want %s and %s", left, got, c.left, c.seconds)
			}
		}
	})
}

// What a container prints is not to be trusted, and neither is how much.
func TestTheClientsOutputIsBounded(t *testing.T) {
	wrote := 0
	e := &clientEngine{run: func(_ context.Context, c dbexec.Cmd) (int, error) {
		line := append(bytes.Repeat([]byte("x"), 32<<10-1), '\n')
		for range 64 { // 2 MiB
			if _, err := c.Stderr.Write(line); err != nil {
				t.Errorf("what the client complains about ends the call: %v", err)
			}
		}
		for range 64 {
			if _, err := c.Stdout.Write(line); err != nil {
				return -1, err
			}
			wrote += len(line)
		}
		return 0, nil
	}}
	_, err := replicaClient(e).query(t.Context(), false, "SELECT 1")
	if err == nil || wrote > 1<<20 {
		t.Errorf("%d bytes taken, err %v", wrote, err)
	}
	if err != nil && strings.Contains(err.Error(), "xxx") {
		t.Error("the error has the output")
	}
}

func TestTheStatementsOfAReplica(t *testing.T) {
	want := "CHANGE REPLICATION SOURCE TO SOURCE_HOST='sitebin-source', SOURCE_PORT=3306, SOURCE_USER='sitebin_replica', " +
		"SOURCE_PASSWORD='" + replicaPassword + "', SOURCE_AUTO_POSITION=1, SOURCE_SSL=1, SOURCE_CONNECT_RETRY=5, SOURCE_RETRY_COUNT=0"
	if sourceSQL(replicaPassword) != want {
		t.Error("the statement that names the source changed")
	}
	want = "SET GLOBAL super_read_only=OFF; SET GLOBAL clone_valid_donor_list='sitebin-source:3307'; " +
		"SET GLOBAL clone_autotune_concurrency=OFF; SET GLOBAL clone_max_concurrency=1; " +
		"SET GLOBAL clone_ssl_ca='', GLOBAL clone_ssl_cert='', GLOBAL clone_ssl_key=''; " +
		"CLONE INSTANCE FROM 'sitebin_replica'@'sitebin-source':3307 IDENTIFIED BY '" + replicaPassword + "' REQUIRE SSL"
	if cloneSQL(replicaPassword) != want {
		t.Error("the statement that copies the source changed")
	}
}
