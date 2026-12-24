package ftp

import (
	"errors"
	"maps"
	"net"
	"sync"
	"time"
)

// maxSessions is how many connections of one holder (Session.Holder) may be
// logged in at a time. A client opens one to browse and one for each transfer
// that runs beside the others: two or three by default, seldom more than eight.
// The passive ports and the disk that running uploads need are shared by all.
const maxSessions = 8

// standsEvery is how often every connection is asked whether its session still
// stands. A command asks by itself, but a client can keep a connection open for
// days without one.
const standsEvery = 5 * time.Second

// passiveWait is how long a passive port waits for the transfer it was opened
// for. That begins once the server has opened the file, and for a resumed
// upload it first copies what the file holds.
const passiveWait = 2 * time.Minute

// Over is what Session.Stands answers when the session is over for good. Its
// connection is closed then, and counts no longer. Any other error refuses the
// command that asked.
type Over string

func (o Over) Error() string { return string(o) }

// session is a connection that is logged in.
type session struct {
	holder string
	stands func() error // Session.Stands
	hangUp func()       // closes the connection
	files  int          // that it is writing
	left   bool         // the connection is gone, or told to go
}

// over reports whether the session is over. It reads the site's settings, so
// nobody waits for sessions.mu meanwhile.
func (s *session) over() bool {
	var o Over
	return s.stands != nil && errors.As(s.stands(), &o)
}

// sessions are the connections that are logged in.
type sessions struct {
	every    time.Duration // standsEvery
	mu       sync.Mutex
	of       map[uint32]*session // by the connection's id
	watching bool
}

// enter counts the connection id as n, in place of what it was counted as, or
// answers false when n's holder has as many as it may. One that is over makes
// room.
func (s *sessions) enter(id uint32, n *session) bool {
	if s.add(id, n) {
		return true
	}
	s.hangUp(func(other uint32, o *session) bool { return other != id && o.holder == n.holder })
	return s.add(id, n)
}

func (s *sessions) add(id uint32, n *session) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for other, o := range s.of {
		if o.holder == n.holder && other != id {
			count++
		}
	}
	if count >= maxSessions {
		return false
	}
	if s.of == nil {
		s.of = map[uint32]*session{}
	}
	s.of[id] = n
	if !s.watching {
		s.watching = true
		go s.watch()
	}
	return true
}

// leave says that the connection is gone. It counts until the files it was
// writing are closed: a transfer that has begun to copy the file it goes on
// with does that to the end.
func (s *sessions) leave(id uint32) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := s.of[id]; n != nil {
		n.left = true
		s.drop(id, n)
	}
}

// opened and closed count a file that n's connection writes. The client may be
// gone before its command opens the file.
func (s *sessions) opened(id uint32, n *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n.files++
	if n.left {
		s.of[id] = n
	}
}

func (s *sessions) closed(id uint32, n *session) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n.files--
	s.drop(id, n)
}

// drop forgets the connection id once n, which it was counted as, has left and
// written its last file. The caller holds mu.
func (s *sessions) drop(id uint32, n *session) {
	if n.left && n.files == 0 && s.of[id] == n {
		delete(s.of, id)
	}
}

// hangUp closes those of the connections that of names whose session is over.
// They leave with it, and count no longer than any other that left.
func (s *sessions) hangUp(of func(id uint32, o *session) bool) {
	s.mu.Lock()
	all := maps.Clone(s.of)
	s.mu.Unlock()
	for id, o := range all {
		if !of(id, o) || !o.over() {
			continue
		}
		s.mu.Lock()
		if s.of[id] == o && !o.left { // not a later login on the same connection
			o.left = true
			s.drop(id, o)
			go o.hangUp() // it may wait for the client's data connection
		}
		s.mu.Unlock()
	}
}

// watch hangs up on sessions that are over, until there is none left.
func (s *sessions) watch() {
	for range time.Tick(s.every) {
		s.hangUp(func(uint32, *session) bool { return true })
		s.mu.Lock()
		s.watching = len(s.of) > 0
		more := s.watching
		s.mu.Unlock()
		if !more {
			return
		}
	}
}

// pasvListener is a passive port. There are few of them for the whole server
// (SITEBIN_FTP_PASV_PORT_MIN to _MAX), and the library keeps one until the
// transfer it was opened for has ended, or for as long as the client is
// connected if none ever begins. It is needed for one data connection only: it
// closes when that is there, and when nobody waits for one after a while.
type pasvListener struct {
	net.Listener
	unused *time.Timer
}

func passivePort(ln net.Listener, wait time.Duration) net.Listener {
	return &pasvListener{Listener: ln, unused: time.AfterFunc(wait, func() { ln.Close() })}
}

func (p *pasvListener) Accept() (net.Conn, error) {
	p.unused.Stop()
	defer p.Listener.Close()
	return p.Listener.Accept()
}

func (p *pasvListener) Close() error {
	p.unused.Stop()
	return p.Listener.Close()
}

// WrapPassiveListener implements ftpserver.MainDriverExtensionPassiveWrapper.
func (d *driver) WrapPassiveListener(ln net.Listener) (net.Listener, error) {
	return passivePort(ln, passiveWait), nil
}
