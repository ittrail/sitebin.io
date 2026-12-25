//go:build ee

package containers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/ittrail/sitebin.io/ee/dbexec"
)

var _ dbexec.Engine = (*Client)(nil)

// Exec runs a command in a running container (dbexec.Engine). Its input and
// output travel on one connection the Engine hands over, which the client
// closes when ctx ends or a writer fails. A socket proxy must allow the
// Engine's /exec routes.
func (c *Client) Exec(ctx context.Context, container string, cmd dbexec.Cmd) (int, error) {
	var created struct {
		ID string `json:"Id"`
	}
	body := map[string]any{"AttachStdin": true, "AttachStdout": true, "AttachStderr": true, "Tty": false, "Cmd": cmd.Argv}
	if err := c.do(ctx, "POST", "/containers/"+container+"/exec", nil, body, &created); err != nil {
		var ee *engineError
		if errors.As(err, &ee) && (ee.Status == 404 || ee.Status == 409) {
			return -1, fmt.Errorf("%w: %w", dbexec.ErrNotRunning, err)
		}
		return -1, err
	}
	if err := c.attachExec(ctx, created.ID, cmd); err != nil {
		if ctx.Err() != nil {
			err = context.Cause(ctx)
		}
		return -1, err
	}
	// The output ended; the exit code follows a moment later.
	for {
		var st struct {
			Running  bool `json:"Running"`
			ExitCode *int `json:"ExitCode"`
		}
		if err := c.do(ctx, "GET", "/exec/"+created.ID+"/json", nil, nil, &st); err != nil {
			return -1, err
		}
		if !st.Running && st.ExitCode != nil {
			return *st.ExitCode, nil
		}
		select {
		case <-ctx.Done():
			return -1, context.Cause(ctx)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// attachExec starts the command and copies its input and output until the
// output ends.
func (c *Client) attachExec(ctx context.Context, id string, cmd dbexec.Cmd) error {
	b, err := json.Marshal(map[string]any{"Detach": false, "Tty": false})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, "POST", c.base+"/exec/"+id+"/start", bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "tcp")
	addr := req.URL.Host
	if req.URL.Port() == "" {
		addr = net.JoinHostPort(req.URL.Hostname(), "80")
	}
	conn, err := c.dial(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	defer conn.Close()
	// Closing the connection is what ends a read or a write that waits.
	defer context.AfterFunc(ctx, func() { conn.Close() })()
	if err := req.Write(conn); err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	br := bufio.NewReaderSize(conn, 64<<10)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return fmt.Errorf("docker: %w", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return &engineError{Status: resp.StatusCode, Msg: string(bytes.TrimSpace(b))}
	}
	if len(cmd.Stdin) > 0 {
		// Beside the output: a command may answer before it read everything.
		// A write that fails shows as the end of the output.
		go conn.Write(cmd.Stdin)
	}
	return copyFrames(br, cmd.Stdout, cmd.Stderr)
}

// copyFrames copies the Engine's multiplexed output: before each piece an
// 8-byte header with its stream and its length. It ends without an error only
// between two pieces.
func copyFrames(r io.Reader, stdout, stderr io.Writer) error {
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(r, hdr); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("docker: %w", err)
		}
		w := stdout
		if hdr[0] == 2 {
			w = stderr
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(hdr[4:]))); err != nil {
			if err == io.EOF {
				err = io.ErrUnexpectedEOF
			}
			return err
		}
	}
}

// dialer opens a connection to the Engine.
type dialer func(ctx context.Context, network, addr string) (net.Conn, error)
