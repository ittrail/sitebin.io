//go:build ee

package cluster

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

// The follower's side of the line to a project's database on the writer
// (dbstream.go). A stream has a connection of its own: the HTTP client's
// would give neither its deadlines nor the end of one side.

// maxStreamAnswer bounds the writer's answer to the request, its headers and
// a refusal's body together.
const maxStreamAnswer = 64 << 10

var (
	errNotADatabase = errors.New("cluster: this names no project's database")
	errStreamAnswer = errors.New("cluster: the writer's answer to the request for a database's stream is not one")
	errStreamEnded  = errors.New("cluster: the connecting took too long, or this node ended or follows another writer now")
)

// DialDatabase connects this follower to the service's database on the
// current writer, and says which server the connection leads to: the UUID
// changes with every start of the writer's server.
//
// The connection has CloseWrite, which ends this node's side and leaves the
// other. It breaks when this node ends and when the cluster state names
// another writer; the caller closes it. ctx bounds the connecting alone.
//
// How the caller closes it tells the writer whether the database's last
// bytes arrived, and a database that stops relies on it. Close after Read
// returned io.EOF and after CloseWrite says that they did, so whoever hands
// the bytes on calls CloseWrite only once its own reader took them all and
// ended. Any other Close breaks the stream, and with it what is under way in
// either direction.
//
// An error for which there is a word is an *UnavailableError, wrapped with
// its cause where it has one; asking again later may help. Any other error
// says that the names are none.
func (n *Node) DialDatabase(ctx context.Context, site, service string, use StreamUse) (net.Conn, string, error) {
	if !dbreplica.ValidSite(site) || !dbreplica.ValidService(service) || !use.Valid() {
		return nil, "", errNotADatabase
	}
	st := n.cur.Load()
	writer, ok := n.forwardTarget()
	if !ok {
		return nil, "", &UnavailableError{dbreplica.ReasonNoConnection}
	}
	peer, ok := st.Node(writer)
	if !ok {
		return nil, "", &UnavailableError{dbreplica.ReasonNoConnection}
	}
	h := &n.streams
	h.mu.Lock()
	opening := cmp.Or(h.opening, streamOpening) + streamOpeningMargin
	h.mu.Unlock()
	opens, cancel := context.WithTimeout(ctx, opening)
	defer cancel()
	s := &databaseStream{streamKey: streamKey{site, service, use}, peer: peer, dialled: true, cancel: cancel}
	if _, refused := n.addStream(s); refused != nil {
		return nil, "", &UnavailableError{refused.reason}
	}
	c, server, err := n.openStream(ctx, opens, s)
	if err != nil {
		h.remove(s)
		n.logStream("cluster: no stream to a database on the writer", s, "error", err)
		return nil, "", err
	}
	return c, server, nil
}

// openStream connects to the writer and asks for the stream s. ctx ends with
// caller, with the time for it, and with s.
func (n *Node) openStream(caller, ctx context.Context, s *databaseStream) (_ *databaseConn, server string, err error) {
	// broken is an error of the way to the writer. When it is only what the
	// end of ctx looked like, it says that instead; and that the caller's
	// context ended only when it did.
	broken := func(err error) error {
		if caller.Err() != nil {
			err = caller.Err()
		} else if ctx.Err() != nil {
			err = errStreamEnded
		}
		return fmt.Errorf("%w: %w", &UnavailableError{dbreplica.ReasonNoConnection}, err)
	}
	addr, err := n.nodeAddress(s.peer.ID)
	if err != nil {
		return nil, "", broken(err)
	}
	d := &net.Dialer{Timeout: dialTimeout, KeepAliveConfig: forwardKeepAlive, Control: dialControl}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, "", broken(err)
	}
	cfg := n.peerTLS()
	cfg.ServerName = pki.ServerName(s.peer.ID)
	c := tls.Client(raw, cfg)
	if refused := n.streams.attach(s, c, true); refused != nil {
		return nil, "", &UnavailableError{refused.reason}
	}
	// What ends ctx ends a read or a write that waits, too.
	stop := context.AfterFunc(ctx, func() { raw.SetDeadline(time.Unix(1, 0)) })
	defer func() {
		if !stop() && err == nil {
			err = broken(errStreamEnded)
		}
		if err != nil {
			cut(c)
		}
	}()

	if err := c.HandshakeContext(ctx); err != nil {
		return nil, "", broken(err)
	}
	req, err := http.NewRequest(http.MethodGet, NodeURL(s.peer.ID, DatabasePath+s.site+"/"+s.service+"/"+string(s.use)), nil)
	if err != nil {
		return nil, "", broken(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", databaseUpgrade)
	if err := req.Write(c); err != nil {
		return nil, "", broken(err)
	}
	br := bufio.NewReader(io.LimitReader(c, maxStreamAnswer))
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		return nil, "", broken(err)
	}
	if err := requireProtocol(resp); err != nil {
		return nil, "", broken(err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		return nil, "", &UnavailableError{refusedReason(resp)}
	}
	server = resp.Header.Get(databaseServerHeader)
	if !asksForStream(resp.Header) || !serverUUIDRe.MatchString(server) {
		return nil, "", broken(errStreamAnswer)
	}
	// The server speaks first, and its first bytes may have come with the
	// answer.
	early, _ := br.Peek(br.Buffered())
	return &databaseConn{Conn: c, n: n, s: s, early: bytes.NewReader(bytes.Clone(early))}, server, nil
}

// refusedReason is the reason a refusal gives. A 404 that is not the
// cluster's own comes from a writer that does not have the route.
func refusedReason(resp *http.Response) dbreplica.Reason {
	var a struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
	}
	b, _ := io.ReadAll(resp.Body) // at most maxStreamAnswer
	if json.Unmarshal(b, &a) != nil {
		a.Error, a.Reason = "", ""
	}
	if resp.StatusCode == http.StatusNotFound && a.Error == "" {
		return dbreplica.ReasonWriterTooOld
	}
	return reasonFrom(a.Reason)
}

// databaseConn is a follower's connection to a database on the writer. It
// reads what came with the writer's answer first.
type databaseConn struct {
	net.Conn // a *tls.Conn
	n        *Node
	s        *databaseStream
	early    *bytes.Reader
	closed   sync.Once

	readAll, saidEnd atomic.Bool // the end was read; this side was ended
}

func (c *databaseConn) Read(p []byte) (int, error) {
	if c.early.Len() > 0 {
		return c.early.Read(p)
	}
	k, err := c.Conn.Read(p)
	if err == io.EOF {
		c.readAll.Store(true)
	}
	return k, err
}

// CloseWrite ends this node's side: the database reads the end, and what it
// still sends arrives.
func (c *databaseConn) CloseWrite() error {
	err := c.Conn.(*tls.Conn).CloseWrite()
	if err == nil {
		c.saidEnd.Store(true)
	}
	return err
}

// Close is an orderly end only once both sides ended, and a reset otherwise
// (DialDatabase).
func (c *databaseConn) Close() error {
	err := net.ErrClosed
	c.closed.Do(func() {
		c.n.streams.remove(c.s)
		if c.readAll.Load() && c.saidEnd.Load() {
			err = c.Conn.Close()
			return
		}
		cut(c.Conn)
		err = nil
	})
	return err
}
