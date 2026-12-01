//go:build ee

package certstore

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"sync"
	"time"
)

// leases is the writer's lock table, in memory: one lease per name, running
// LockLease from its grant or last refresh. A lease that ran out is free,
// and is forgotten at the next grant. A writer that restarts starts empty.
type leases struct {
	now  func() time.Time
	mu   sync.Mutex
	held map[string]lease
}

type lease struct {
	token string
	until time.Time // free from this instant on
}

func newLeases(now func() time.Time) *leases {
	return &leases{now: now, held: map[string]lease{}}
}

// newLockToken is 16 random bytes in hex.
func newLockToken() string {
	b := make([]byte, 16)
	rand.Read(b) // never fails (crypto/rand)
	return hex.EncodeToString(b)
}

// sameToken compares two tokens in constant time; an empty token matches
// nothing.
func sameToken(a, b string) bool {
	return a != "" && subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// lock grants name to a new holder and returns its token, unless a lease
// that has not run out holds it.
func (l *leases) lock(name string) (string, bool) {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	for n, le := range l.held {
		if !now.Before(le.until) {
			delete(l.held, n)
		}
	}
	if _, ok := l.held[name]; ok {
		return "", false
	}
	tok := newLockToken()
	l.held[name] = lease{token: tok, until: now.Add(LockLease)}
	return tok, true
}

// refresh runs name's lease LockLease from now, when token holds it and it
// has not run out.
func (l *leases) refresh(name, token string) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	le, ok := l.held[name]
	if !ok || !now.Before(le.until) || !sameToken(token, le.token) {
		return false
	}
	le.until = now.Add(LockLease)
	l.held[name] = le
	return true
}

// unlock frees name, when token holds it. A lease that ran out was lost to
// its holder: its unlock is refused, and the lease goes all the same.
func (l *leases) unlock(name, token string) bool {
	now := l.now()
	l.mu.Lock()
	defer l.mu.Unlock()
	le, ok := l.held[name]
	if !ok || !sameToken(token, le.token) {
		return false
	}
	delete(l.held, name)
	return now.Before(le.until)
}
