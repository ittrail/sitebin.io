//go:build ee

package containers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/dbexec"
)

// execEngine is the Engine's three exec routes; talk is the conversation on
// the hijacked connection.
type execEngine struct {
	t       *testing.T
	talk    func(in *bufio.Reader, out io.Writer)
	exit    int
	create  int // the create's status; 0 is 201
	created map[string]any
	gone    chan struct{} // closed when the client's side ended
}

func frame(w io.Writer, stream byte, s string) {
	hdr := make([]byte, 8)
	hdr[0] = stream
	binary.BigEndian.PutUint32(hdr[4:], uint32(len(s)))
	w.Write(append(hdr, s...))
}

func (e *execEngine) serve() *Client {
	e.gone = make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1.45/containers/{id}/exec", func(w http.ResponseWriter, r *http.Request) {
		json.NewDecoder(r.Body).Decode(&e.created)
		if e.create != 0 {
			w.WriteHeader(e.create)
			io.WriteString(w, `{"message":"container c1 is not running"}`)
			return
		}
		w.WriteHeader(201)
		io.WriteString(w, `{"Id":"e1"}`)
	})
	mux.HandleFunc("POST /v1.45/exec/e1/start", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.Header.Get("Upgrade") != "tcp" || body["Detach"] != false {
			w.WriteHeader(400)
			return
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			e.t.Error(err)
			return
		}
		defer conn.Close()
		io.WriteString(conn, "HTTP/1.1 101 UPGRADED\r\nContent-Type: application/vnd.docker.multiplexed-stream\r\nConnection: Upgrade\r\nUpgrade: tcp\r\n\r\n")
		if e.talk != nil {
			e.talk(rw.Reader, conn)
			return
		}
		io.Copy(io.Discard, rw.Reader)
		close(e.gone)
	})
	mux.HandleFunc("GET /v1.45/exec/e1/json", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"Running": false, "ExitCode": e.exit})
	})
	srv := httptest.NewServer(mux)
	e.t.Cleanup(srv.Close)
	c, err := NewClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

func TestExecCarriesInputOutputAndExitCode(t *testing.T) {
	var got string
	e := &execEngine{t: t, exit: 3, talk: func(in *bufio.Reader, out io.Writer) {
		b := make([]byte, 5)
		io.ReadFull(in, b)
		got = string(b)
		frame(out, 1, "one ")
		frame(out, 2, "warned")
		frame(out, 1, "two")
	}}
	var stdout, stderr bytes.Buffer
	exit, err := e.serve().Exec(context.Background(), "c1", dbexec.Cmd{Argv: []string{"sh", "-c", "x"}, Stdin: []byte("hello"), Stdout: &stdout, Stderr: &stderr})
	if err != nil || exit != 3 {
		t.Fatalf("exit %d, err %v", exit, err)
	}
	if got != "hello" || stdout.String() != "one two" || stderr.String() != "warned" {
		t.Errorf("input %q, stdout %q, stderr %q", got, stdout.String(), stderr.String())
	}
	want := map[string]any{"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": false, "Cmd": []any{"sh", "-c", "x"}}
	if !reflect.DeepEqual(e.created, want) {
		t.Errorf("created %v, want %v", e.created, want)
	}
}

// The command holds a leash on its input, so the client must hang up when the
// caller no longer waits, and not wait for the command.
func TestExecHangsUpWhenTheContextEnds(t *testing.T) {
	e := &execEngine{t: t}
	c := e.serve()
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := c.Exec(ctx, "c1", dbexec.Cmd{Argv: []string{"x"}, Stdout: io.Discard, Stderr: io.Discard})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	select {
	case <-e.gone:
	case <-time.After(5 * time.Second):
		t.Error("the connection stayed open")
	}
}

func TestExecEndsWithTheWritersError(t *testing.T) {
	e := &execEngine{t: t, talk: func(in *bufio.Reader, out io.Writer) {
		frame(out, 1, "x")
		io.Copy(io.Discard, in)
	}}
	full := errors.New("disk full")
	_, err := e.serve().Exec(context.Background(), "c1", dbexec.Cmd{Argv: []string{"x"}, Stdout: failWriter{full}, Stderr: io.Discard})
	if !errors.Is(err, full) {
		t.Errorf("err = %v", err)
	}
}

type failWriter struct{ err error }

func (f failWriter) Write([]byte) (int, error) { return 0, f.err }

// An output cut inside a frame is a broken connection, never an end.
func TestExecRefusesACutStream(t *testing.T) {
	e := &execEngine{t: t, talk: func(_ *bufio.Reader, out io.Writer) {
		out.Write([]byte{1, 0, 0, 0, 0, 0, 0, 9, 'h', 'a', 'l', 'f'})
	}}
	if _, err := e.serve().Exec(context.Background(), "c1", dbexec.Cmd{Argv: []string{"x"}, Stdout: io.Discard, Stderr: io.Discard}); err == nil {
		t.Error("no error")
	}
}

func TestExecSaysWhenTheContainerDoesNotRun(t *testing.T) {
	for _, status := range []int{404, 409} {
		e := &execEngine{t: t, create: status}
		_, err := e.serve().Exec(context.Background(), "c1", dbexec.Cmd{Argv: []string{"x"}, Stdout: io.Discard, Stderr: io.Discard})
		if !errors.Is(err, dbexec.ErrNotRunning) {
			t.Errorf("%d: err = %v", status, err)
		}
	}
}
