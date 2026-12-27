//go:build ee

package cluster

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// The writer's side of the line on which a follower reaches a project's
// database: a request on the cluster's listener, behind the peer gate like
// every other, is switched to a raw stream of bytes to the database the
// writer's source names. The follower's side is dbdial.go.
//
//	GET /cluster/v1/database/{site}/{service}/{use}
//	Connection: Upgrade
//	Upgrade: sitebin-database
//
// answers 101 with the UUID of the server the stream leads to in
// Sitebin-Database-Server, or a refusal in the cluster's error shape with
// the word for a replica's state beside it:
//
//	{"error": "UNAVAILABLE", "message": "...", "reason": "stopped"}
//
// The request names a site, a service and a use, and nothing else. What is
// dialled is the source's decision alone.

// DatabasePath is where the streams to projects' databases begin; the site,
// the service and the use follow.
const DatabasePath = "/cluster/v1/database/"

const (
	databaseUpgrade      = "sitebin-database"
	databaseServerHeader = "Sitebin-Database-Server"
)

// How many streams the writer carries: to one database for one node, and in
// all.
//
// Of those in all, each follower has the same share, and none more than half
// even while it is alone. So one with many databases leaves room for the
// others and for one that joins, and 256 are one lasting stream for each of
// some 250 databases, with a few for checks. Streams granted while there
// were fewer followers stay.
const (
	streamsPerNode = 6
	streamsInAll   = 512
)

const (
	// streamOpening bounds the source's answer. The follower waits
	// streamOpeningMargin longer, so that it hears of a source that took too
	// long.
	streamOpening       = 10 * time.Second
	streamOpeningMargin = 5 * time.Second
	// halfOpenStandstill is how long a stream may stand still one side of
	// which ended. A stream neither side of which ended may be idle for good.
	halfOpenStandstill = 30 * time.Second
	// streamUserTimeout is the writer's TCP_USER_TIMEOUT for both sides of a
	// stream. It is longer than the one of the calls between members
	// (tcpUserTimeout), which also cuts a live member that reads nothing for
	// that long: a server that copies another one, or applies what it got,
	// may do that. It is also how long a follower that vanished keeps an
	// idle stream: with it the kernel no longer counts the keep-alive's
	// probes.
	streamUserTimeout = 2 * time.Minute
	// busyWarnEvery spaces the warnings about the limits.
	busyWarnEvery = time.Minute
)

// DatabaseRefusal is how long CloseDatabaseStreams and DrainDatabaseStreams
// refuse new streams at most. It has to last from the call until the
// database has stopped: after that the source says so itself, however long
// the change of the writer still takes. It ends by itself because a start of
// a database that did not end it would leave the replicas without their
// connection, with no word of why.
const DatabaseRefusal = 5 * time.Minute

// StreamUse says what a stream to a database is for.
type StreamUse = dbreplica.StreamUse

const (
	StreamReplication = dbreplica.StreamReplication
	StreamChecks      = dbreplica.StreamChecks
)

// UnavailableError says why there is no stream to a database.
type UnavailableError struct{ Reason dbreplica.Reason }

func (e *UnavailableError) Error() string {
	return "cluster: no connection to the database: " + e.Reason.Text()
}

// Why is the word for dbreplica.ReasonOf.
func (e *UnavailableError) Why() dbreplica.Reason { return e.Reason }

// databaseSource is the writer's way to a project's database: a connection
// to it and the UUID of the server behind it.
type databaseSource func(ctx context.Context, site, service string) (net.Conn, string, error)

// SetDatabaseSource gives the writer its way to the projects' databases:
// a connection to the service's database, and the UUID of the server that
// connection leads to. Until it is set, followers are told to try again.
//
// fn alone decides what is dialled. An *UnavailableError it returns, wrapped
// or not, carries its reason to the follower, and an error that is
// ext.ErrSiteGone says that there is no such site. The text of an error goes
// nowhere. fn makes sure that the UUID is the connection's: a server that
// started again between the question for its UUID and the dial is another
// one, and fn refuses. It returns once ctx ends; a connection it returns
// beside an error, or too late, is closed.
func (n *Node) SetDatabaseSource(fn func(ctx context.Context, site, service string) (net.Conn, string, error)) {
	h := &n.streams
	h.mu.Lock()
	defer h.mu.Unlock()
	h.source = fn
}

// CloseDatabaseStreams ends every stream of that use from the service's
// database to a follower, at once, and refuses new ones as stopped until
// OpenDatabaseStreams, for DatabaseRefusal at most; another call renews that.
func (n *Node) CloseDatabaseStreams(site, service string, use StreamUse) {
	h := &n.streams
	h.mu.Lock()
	defer h.mu.Unlock()
	h.shutLocked(site, service, use)
	for s := range h.open {
		if s.serves(site, service, use) {
			h.endLocked(s, refusedStopped)
		}
	}
}

// OpenDatabaseStreams ends the refusals of CloseDatabaseStreams and
// DrainDatabaseStreams for every use of the service's database: whoever
// starts a project's database calls it, so that the replicas need not wait
// until the refusals end by themselves.
func (n *Node) OpenDatabaseStreams(site, service string) {
	h := &n.streams
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, use := range []StreamUse{StreamReplication, StreamChecks} {
		delete(h.shut, streamKey{site, service, use})
	}
}

type streamKey struct {
	site, service string
	use           StreamUse
}

// databaseStreams are the streams to databases a node carries, on either
// side: as the writer, those it serves, and as a follower, those it dialled.
// The zero value has none and no source.
type databaseStreams struct {
	mu     sync.Mutex
	source databaseSource
	open   map[*databaseStream]struct{}
	// shut are the uses that are refused while a database stops, and until
	// when.
	shut map[streamKey]time.Time
	// ended: the node ended, and no stream begins any more.
	ended bool
	// busyWarned is when a warning last said that a limit is reached.
	busyWarned time.Time

	// For this package's tests only: the limits' and bounds' other values,
	// and the clock.
	maxAll                        int
	standstill, halfOpen, opening time.Duration
	clock                         func() time.Time
}

// clockLocked is the clock the streams' own bounds go by.
func (h *databaseStreams) clockLocked() func() time.Time {
	if h.clock != nil {
		return h.clock
	}
	return time.Now
}

// databaseStream is one stream. It is in the node's databaseStreams, and
// counted, from before the source is asked until its last goroutine ended.
type databaseStream struct {
	streamKey
	peer    NodeEntry // the member at the other end
	dialled bool      // this node's own, as a follower

	// cancel ends the opening.
	cancel context.CancelFunc

	// The rest is guarded by databaseStreams.mu.
	begun bool       // bytes may pass
	end   *refusal   // set once the stream was ended from outside, and why
	conns []net.Conn // closed when it is

	// moved counts the bytes that went on to the other side; raw is the
	// connection to the follower, below TLS.
	moved atomic.Int64
	raw   *net.TCPConn

	// holds: bytes of the database's wait here for the follower's connection
	// to take them.
	holds atomic.Bool

	// passed: the database ended, and all it sent went on to the follower.
	passed atomic.Bool

	// clean: the stream ended by itself: the database ended it, and the
	// follower read it to there, ended its side and closed. It is set before
	// done is closed, and read after.
	clean bool
	done  chan struct{}
}

// serves reports whether s is a stream this node serves of that use of the
// service.
func (s *databaseStream) serves(site, service string, use StreamUse) bool {
	return !s.dialled && s.streamKey == streamKey{site, service, use}
}

// refusal is an answer to a follower that gets no stream.
type refusal struct {
	status int
	code   string
	reason dbreplica.Reason
	limit  string // the one a busy writer reached, for its own log
}

// The refusals' codes that are the streams' own.
const (
	codeUnavailable = "UNAVAILABLE" // status 409: the reason says why
	codeNoSite      = "NO_SITE"     // status 404
	codeUnreachable = "UNREACHABLE" // status 502: the database did not answer as it must
)

var (
	refusedNotReady    = refusal{http.StatusServiceUnavailable, codeNotReady, dbreplica.ReasonNoConnection, ""}
	refusedBusy        = refusal{http.StatusServiceUnavailable, repl.CodeBusy, dbreplica.ReasonNoConnection, ""}
	refusedNotWriter   = refusal{http.StatusConflict, codeNotWriter, dbreplica.ReasonNoConnection, ""}
	refusedNoMember    = refusal{http.StatusForbidden, "NOT_A_MEMBER", dbreplica.ReasonNoConnection, ""}
	refusedStopped     = refusal{http.StatusConflict, codeUnavailable, dbreplica.ReasonStopped, ""}
	refusedNoSite      = refusal{http.StatusNotFound, codeNoSite, dbreplica.ReasonStopped, ""}
	refusedUnreachable = refusal{http.StatusBadGateway, codeUnreachable, dbreplica.ReasonNoConnection, ""}
)

// refusalFor is the answer to a source's error.
func refusalFor(err error) refusal {
	var ue *UnavailableError
	switch {
	case errors.As(err, &ue):
		return refusal{http.StatusConflict, codeUnavailable, reasonFrom(string(ue.Reason)), ""}
	case errors.Is(err, ext.ErrSiteGone):
		return refusedNoSite
	}
	return refusedUnreachable
}

var (
	reasonRe     = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)
	serverUUIDRe = regexp.MustCompile(`^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// reasonFrom is the reason word says, one of a later version included.
// Anything that is no such word is no connection.
func reasonFrom(word string) dbreplica.Reason {
	if !reasonRe.MatchString(word) {
		return dbreplica.ReasonNoConnection
	}
	return dbreplica.Reason(word)
}

func (h *databaseStreams) shutLocked(site, service string, use StreamUse) {
	if h.shut == nil {
		h.shut = map[streamKey]time.Time{}
	}
	now := h.clockLocked()()
	maps.DeleteFunc(h.shut, func(_ streamKey, until time.Time) bool { return !now.Before(until) })
	h.shut[streamKey{site, service, use}] = now.Add(DatabaseRefusal)
}

// endLocked ends s because of something other than its two sides: one that
// only opens is refused with r, one that carries bytes is cut. A stream this
// node dialled is gone with that; one it serves once its goroutines ended.
func (h *databaseStreams) endLocked(s *databaseStream, r refusal) {
	if s.end != nil {
		return
	}
	s.end = &r
	s.cancel()
	for _, c := range s.conns {
		cut(c)
	}
	if s.dialled {
		delete(h.open, s)
	}
}

// cutStream ends s because one of its sides broke.
func (h *databaseStreams) cutStream(s *databaseStream) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.endLocked(s, refusedUnreachable)
}

func (h *databaseStreams) remove(s *databaseStream) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.open, s)
}

// cut closes a connection without waiting for anything. The other side
// learns that it broke, rather than that it ended.
func cut(c net.Conn) {
	if t := tcpOf(c); t != nil {
		_ = t.SetLinger(0)
		c = t
	}
	c.Close()
}

// tcpOf is the TCP connection below c, or nil.
func tcpOf(c net.Conn) *net.TCPConn {
	if t, ok := c.(*tls.Conn); ok {
		c = t.NetConn()
	}
	if e, ok := c.(*endNoted); ok {
		return e.TCPConn
	}
	t, _ := c.(*net.TCPConn)
	return t
}

// endNoting is the cluster's listener, whose connections note their own end.
type endNoting struct{ net.Listener }

func (l endNoting) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if t, ok := c.(*net.TCPConn); ok && err == nil {
		return &endNoted{TCPConn: t}, nil
	}
	return c, err
}

// endNoted is a connection below TLS that notes when it was read to its end.
// TLS says io.EOF for that, as it does for the other side's word that it ended
// (close_notify), but it does not read on once it has the word. So an end with
// the note came without the word: the other side broke, and something on the
// way made an ordinary end of it, as a proxy does.
type endNoted struct {
	*net.TCPConn
	ended atomic.Bool
}

func (c *endNoted) Read(p []byte) (int, error) {
	k, err := c.TCPConn.Read(p)
	if err == io.EOF {
		c.ended.Store(true)
	}
	return k, err
}

// endedWithoutWord reports whether the end that was read from c is one that
// the other side did not say.
func endedWithoutWord(c *tls.Conn) bool {
	e, ok := c.NetConn().(*endNoted)
	return ok && e.ended.Load()
}

// standsLocked is why the state in memory does not let s go on, or nil: this
// node serves it and is not the writer now, or the member at its other end is
// not the writer or not a member any more.
func (n *Node) standsLocked(s *databaseStream) *refusal {
	st := n.cur.Load()
	switch {
	case n.streams.ended:
		return &refusedNotReady
	case s.dialled && (st == nil || st.Writer != s.peer.ID), !s.dialled && !n.writerNow():
		return &refusedNotWriter
	case !st.Lists(s.peer.ID, s.peer.Fingerprint):
		return &refusedNoMember
	}
	return nil
}

// sweepDatabaseStreams ends the streams the state in memory does not let go
// on. setCur calls it with every new one, so it reads no file and takes no
// lock but the streams'.
func (n *Node) sweepDatabaseStreams() {
	h := &n.streams
	h.mu.Lock()
	defer h.mu.Unlock()
	for s := range h.open {
		if r := n.standsLocked(s); r != nil {
			h.endLocked(s, *r)
		}
	}
}

// endDatabaseStreams ends every stream with the node's ctx, before the
// listener waits for its requests, and lets none begin after that.
func (n *Node) endDatabaseStreams(ctx context.Context) {
	<-ctx.Done()
	h := &n.streams
	h.mu.Lock()
	defer h.mu.Unlock()
	h.ended = true
	for s := range h.open {
		h.endLocked(s, refusedNotReady)
	}
}

// addStream counts s, or says why there is no stream. A stream this node
// serves needs a source and room.
func (n *Node) addStream(s *databaseStream) (databaseSource, *refusal) {
	h := &n.streams
	h.mu.Lock()
	defer h.mu.Unlock()
	if r := n.standsLocked(s); r != nil {
		return nil, r
	}
	if !s.dialled {
		if h.source == nil {
			return nil, &refusedNotReady
		}
		if until, shut := h.shut[s.streamKey]; shut && h.clockLocked()().Before(until) {
			return nil, &refusedStopped
		}
		if limit := h.fullLocked(s, len(n.cur.Load().Nodes)-1); limit != "" {
			busy := refusedBusy
			busy.limit = limit
			return nil, &busy
		}
	}
	if h.open == nil {
		h.open = map[*databaseStream]struct{}{}
	}
	h.open[s] = struct{}{}
	return h.source, nil
}

// fullLocked names the limit that leaves no room for s in a cluster with that
// many followers, or is "".
func (h *databaseStreams) fullLocked(s *databaseStream, followers int) string {
	all, node, same := 0, 0, 0
	for o := range h.open {
		if o.dialled {
			continue
		}
		all++
		if o.peer.ID != s.peer.ID {
			continue
		}
		node++
		if o.site == s.site && o.service == s.service {
			same++
		}
	}
	inAll := cmp.Or(h.maxAll, streamsInAll)
	share := inAll / max(followers, 2)
	switch {
	case same >= streamsPerNode:
		return fmt.Sprintf("%d to one database for one node", streamsPerNode)
	case node >= share:
		return fmt.Sprintf("%d for one node", share)
	case all >= inAll:
		return fmt.Sprintf("%d in all", inAll)
	}
	return ""
}

// warnBusy says that a follower met a limit, at most once a minute.
func (n *Node) warnBusy(s *databaseStream, limit string) {
	h := &n.streams
	h.mu.Lock()
	now := h.clockLocked()()
	warn := h.busyWarned.IsZero() || now.Sub(h.busyWarned) >= busyWarnEvery
	if warn {
		h.busyWarned = now
	}
	all := len(h.open)
	h.mu.Unlock()
	if warn {
		n.o.Logger.Warn("cluster: a follower gets no further stream to a database: a limit is reached",
			"node", s.peer.Name, "site", s.site, "service", s.service, "limit", limit, "streams", all)
	}
}

// attach makes c one of the connections that end with s, and with begins has
// bytes pass from here on. When s was ended meanwhile it closes c and says
// why.
func (h *databaseStreams) attach(s *databaseStream, c net.Conn, begins bool) *refusal {
	h.mu.Lock()
	defer h.mu.Unlock()
	if s.end != nil {
		cut(c)
		return s.end
	}
	s.conns = append(s.conns, c)
	s.begun = s.begun || begins
	return nil
}

// asksForStream reports whether h asks to upgrade to a database's stream.
func asksForStream(h http.Header) bool {
	if !strings.EqualFold(h.Get("Upgrade"), databaseUpgrade) {
		return false
	}
	for _, v := range h.Values("Connection") {
		for t := range strings.SplitSeq(v, ",") {
			if strings.EqualFold(strings.TrimSpace(t), "upgrade") {
				return true
			}
		}
	}
	return false
}

// serveDatabase answers a follower's request for a stream (DatabasePath).
func (n *Node) serveDatabase(w http.ResponseWriter, r *http.Request) {
	key := streamKey{r.PathValue("site"), r.PathValue("service"), StreamUse(r.PathValue("use"))}
	if !dbreplica.ValidSite(key.site) || !dbreplica.ValidService(key.service) || !key.use.Valid() {
		n.refuse(w, r, http.StatusBadRequest, codeBadRequest, "the path does not name a project's database")
		return
	}
	if r.Method != http.MethodGet || r.ContentLength != 0 || !asksForStream(r.Header) {
		n.refuse(w, r, http.StatusBadRequest, codeBadRequest, "the request does not ask for a database's stream")
		return
	}
	peer, ok := PeerFrom(r.Context())
	if !ok {
		n.refuse(w, r, http.StatusForbidden, refusedNoMember.code, "this certificate is not listed in the cluster state")
		return
	}
	n.streams.mu.Lock()
	opening := cmp.Or(n.streams.opening, streamOpening)
	n.streams.mu.Unlock()
	ctx, cancel := context.WithTimeout(r.Context(), opening)
	defer cancel()
	s := &databaseStream{streamKey: key, peer: peer, cancel: cancel, done: make(chan struct{})}
	source, refused := n.addStream(s)
	if refused != nil {
		if refused.limit != "" {
			n.warnBusy(s, refused.limit)
		}
		n.refuseStream(w, s, *refused, nil)
		return
	}
	relays := false
	defer func() {
		if !relays {
			n.streams.remove(s)
			close(s.done)
		}
	}()

	db, server, err := source(ctx, key.site, key.service)
	if err == nil {
		switch {
		case db == nil:
			err = errNoDatabaseConn
		case !serverUUIDRe.MatchString(server):
			err = errNoServerUUID
		default:
			err = ctx.Err()
		}
	}
	if err != nil {
		if db != nil {
			db.Close()
		}
		why := refusalFor(err)
		n.streams.mu.Lock()
		if s.end != nil {
			why = *s.end
		}
		n.streams.mu.Unlock()
		n.refuseStream(w, s, why, err)
		return
	}
	if refused := n.streams.attach(s, db, false); refused != nil {
		n.refuseStream(w, s, *refused, nil)
		return
	}

	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		cut(db)
		n.refuseStream(w, s, refusedNotReady, err)
		return
	}
	follower, isTLS := conn.(*tls.Conn)
	if !isTLS || tcpOf(follower) == nil {
		cut(db)
		conn.Close()
		return
	}
	s.raw = tcpOf(follower)
	for _, t := range []*net.TCPConn{s.raw, tcpOf(db)} {
		if t != nil { // a side that is gone without a word is found by this
			_ = t.SetKeepAliveConfig(forwardKeepAlive)
			setUserTimeout(t, streamUserTimeout)
		}
	}
	// The follower may have sent its first bytes right behind the request.
	early, _ := rw.Reader.Peek(rw.Reader.Buffered())
	early = bytes.Clone(early)
	if n.streams.attach(s, follower, true) != nil {
		return // both are closed, and the follower tries again
	}
	_ = follower.SetWriteDeadline(time.Now().Add(dialTimeout))
	if _, err := fmt.Fprintf(follower, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: %s\r\n%s: %d\r\n%s: %s\r\n\r\n",
		databaseUpgrade, ProtocolHeader, Protocol, databaseServerHeader, server); err != nil {
		n.streams.cutStream(s)
		return
	}
	_ = follower.SetDeadline(time.Time{})
	relays = n.spawn(func(context.Context) {
		defer close(s.done)
		defer n.streams.remove(s)
		n.logStream("cluster: a stream to a database began", s)
		n.relay(s, follower, early, db)
		n.logStream("cluster: a stream to a database ended", s, "by itself", s.clean)
	})
	if !relays { // the node ended
		n.streams.cutStream(s)
	}
}

var (
	errNoDatabaseConn = errors.New("the source gave no connection")
	errNoServerUUID   = errors.New("the source named no server")
)

// logStream logs at Debug: a replica comes back every few seconds for as
// long as its database is away, and its own state says why.
func (n *Node) logStream(msg string, s *databaseStream, args ...any) {
	n.o.Logger.Debug(msg, append([]any{"node", s.peer.Name, "site", s.site, "service", s.service, "use", string(s.use)}, args...)...)
}

// refuseStream answers a refusal. err is the source's or nil; of its text,
// which may be a server's, neither the answer nor the log has anything.
func (n *Node) refuseStream(w http.ResponseWriter, s *databaseStream, r refusal, err error) {
	n.logStream("cluster: a stream to a database is refused", s, "code", r.code, "reason", string(r.reason), "cause", causeWord(err))
	b, _ := json.Marshal(struct {
		Error   string           `json:"error"`
		Message string           `json:"message"`
		Reason  dbreplica.Reason `json:"reason"`
	}{r.code, r.reason.Text(), r.reason})
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Connection", "close")
	w.WriteHeader(r.status)
	w.Write(b)
}

// causeWord says what kind of error err is: the kernel's word for a
// connection that failed, and never the error's own text.
func causeWord(err error) string {
	var ue *UnavailableError
	var errno syscall.Errno
	switch {
	case err == nil, errors.As(err, &ue), errors.Is(err, ext.ErrSiteGone):
		return "" // the reason says it
	case errors.Is(err, errNoDatabaseConn), errors.Is(err, errNoServerUUID):
		return err.Error()
	case errors.Is(err, context.DeadlineExceeded):
		return "it took too long"
	case errors.Is(err, context.Canceled):
		return "it was called off"
	case errors.As(err, &errno):
		return errno.Error()
	}
	return "it failed"
}

// relay carries the bytes of s between the follower and the database until
// both sides ended, and closes both. early is what the follower sent before.
//
// A side that ends is passed on as an end of that side: the bytes under way
// arrive first, and the other direction goes on. A database that breaks is
// passed on in the same way, because what it sent before is worth having. A
// follower that breaks, or that is gone before it read all the database has
// to say, ends the stream at once. Once one side ended, the stream may not
// stand still for long.
func (n *Node) relay(s *databaseStream, follower *tls.Conn, early []byte, db net.Conn) {
	var (
		wg                     sync.WaitGroup
		followerEnded          = make(chan struct{}) // its side of the stream
		upDone, downDone       = make(chan struct{}), make(chan struct{})
		upClean, downClean     bool // written before their channels are closed
		databaseEnded, dropped atomic.Bool
	)
	wg.Add(2)
	go func() {
		defer wg.Done()
		defer close(upDone)
		ended := n.passUp(s, early, follower, db, &databaseEnded, &dropped)
		close(followerEnded)
		if !ended {
			return
		}
		// Only how its connection ends says whether the follower took what
		// the database sent (databaseConn.Close): by a reset if it did not. A
		// process that is gone may leave an ordinary end, but with bytes that
		// nobody took behind it.
		_, err := io.Copy(io.Discard, s.raw)
		upClean = err == nil && s.passed.Load() && unsentBytes(s.raw) == 0
		if !upClean {
			n.streams.cutStream(s)
		}
	}()
	go func() {
		defer wg.Done()
		defer close(downDone)
		downClean = n.passDown(s, follower, db, &databaseEnded)
	}()

	select {
	case <-followerEnded:
	case <-downDone:
	}
	n.streams.mu.Lock()
	bound, clock := cmp.Or(n.streams.halfOpen, halfOpenStandstill), n.streams.clockLocked()
	n.streams.mu.Unlock()
	tick := time.NewTicker(lookEvery(bound))
	defer tick.Stop()
	still := newStillness(s, clock)
	for up, down := upDone, downDone; up != nil || down != nil; {
		select {
		case <-up:
			up = nil
		case <-down:
			down = nil
		case <-tick.C:
			if still.lasts() >= bound {
				n.streams.cutStream(s)
			}
		}
	}
	s.clean = upClean && downClean && !dropped.Load()
	follower.Close()
	db.Close()
	wg.Wait()
}

// passUp passes on what the follower sends, and then its end. It reports
// false when the follower broke, or ended without a word of its own: the
// stream is cut then. early is what it sent before. A database that
// takes nothing more is no reason to end: what it sent may still be on its
// way to the follower, so the follower is read on, and dropped says that
// bytes were lost although the database had not ended.
func (n *Node) passUp(s *databaseStream, early []byte, follower *tls.Conn, db net.Conn, databaseEnded, dropped *atomic.Bool) bool {
	from := io.MultiReader(bytes.NewReader(early), follower)
	buf := make([]byte, streamBuffer)
	takes := true
	for {
		k, err := from.Read(buf)
		if k > 0 && takes {
			// Asked before the write: its failure uses up the error that
			// the reader of the database would otherwise see.
			ended := databaseEnded.Load()
			if _, werr := db.Write(buf[:k]); werr == nil {
				s.moved.Add(int64(k))
			} else {
				takes = false
				if !ended {
					dropped.Store(true)
				}
			}
		}
		switch {
		case err == io.EOF && !endedWithoutWord(follower):
			if h, ok := db.(halfCloser); ok && takes {
				_ = h.CloseWrite() // fails only on a connection that ended
			}
			return true
		case err != nil:
			n.streams.cutStream(s)
			return false
		}
	}
}

// passDown passes on what the database sends, and then its end. It reports
// whether the database ended rather than broke, and all of it went on. A
// follower that takes nothing more ends the stream.
func (n *Node) passDown(s *databaseStream, follower *tls.Conn, db net.Conn, databaseEnded *atomic.Bool) bool {
	buf := make([]byte, streamBuffer)
	for {
		k, err := db.Read(buf)
		if err == io.EOF {
			databaseEnded.Store(true)
		}
		if k > 0 {
			s.holds.Store(true)
			if _, werr := follower.Write(buf[:k]); werr != nil {
				n.streams.cutStream(s)
				return false
			}
			s.moved.Add(int64(k))
			s.holds.Store(false)
		}
		if err == nil {
			continue
		}
		s.passed.Store(true)
		if cerr := follower.CloseWrite(); cerr != nil {
			// The follower is gone, or the kernel holds so much for it that
			// the end found no room in 5 s. The kernel's own end still goes
			// behind the bytes.
			_ = s.raw.CloseWrite()
			return false
		}
		return err == io.EOF
	}
}

// streamBuffer is what a stream holds in each direction.
const streamBuffer = 32 << 10

type halfCloser interface{ CloseWrite() error }

// stillness tells how long nothing has moved on a stream: no byte went on to
// the other side, and the follower took none of what the kernel holds for
// it. On a slow link that is megabytes.
type stillness struct {
	s      *databaseStream
	clock  func() time.Time
	moved  int64
	unsent int
	since  time.Time
}

func newStillness(s *databaseStream, clock func() time.Time) *stillness {
	return &stillness{s: s, clock: clock, moved: s.moved.Load(), unsent: unsentBytes(s.raw), since: clock()}
}

// lasts asks for the time before it looks, and again after a look that saw
// something move, so that a pause of this process in between is never taken
// for a standstill.
func (st *stillness) lasts() time.Duration {
	now := st.clock()
	moved, unsent := st.s.moved.Load(), unsentBytes(st.s.raw)
	if moved != st.moved || unsent != st.unsent {
		st.moved, st.unsent, st.since = moved, unsent, st.clock()
		return 0
	}
	return now.Sub(st.since)
}

// lookEvery is how often a stream is looked at that may stand still for
// bound.
func lookEvery(bound time.Duration) time.Duration {
	return max(min(bound/10, 250*time.Millisecond), time.Millisecond)
}
