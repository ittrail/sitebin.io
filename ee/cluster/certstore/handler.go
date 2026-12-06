//go:build ee

package certstore

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
)

// The protocol's refusals, in the cluster's wire error shape.
const (
	codeBadKey         = "BAD_KEY"            // 400: a key or lock name the protocol refuses
	codeNotFound       = "NOT_FOUND"          // 404: no value at the key, or no such operation
	codeMethod         = "METHOD_NOT_ALLOWED" // 405
	codeLocked         = "LOCKED"             // 409, Retry-After: 1
	codeLockLost       = "LOCK_LOST"          // 409
	codeExists         = "EXISTS"             // 409: a follower's store of a local CA's root file the writer holds
	codeNotWriter      = "NOT_WRITER"         // 409: the cluster's code; the Fence refused a store or a delete
	codeTooLarge       = "TOO_LARGE"          // 413
	codeInternal       = "INTERNAL"           // 500: the disk failed
	codeIncompleteBody = "INCOMPLETE_BODY"    // 503: the value did not arrive whole
)

// codeNotReady is a relay's 503 when the writer does not answer.
const codeNotReady = "NOT_READY" // repl.CodeNotReady is not importable here

// lockRetryAfter is a LOCKED answer's Retry-After, in seconds: the module's
// acquire poll.
const lockRetryAfter = 1

// opMethods are the protocol's operations and the one method each takes.
var opMethods = map[string]string{
	"load":    http.MethodGet,
	"stat":    http.MethodGet,
	"store":   http.MethodPut,
	"delete":  http.MethodPost,
	"lock":    http.MethodPost,
	"refresh": http.MethodPost,
	"unlock":  http.MethodPost,
}

// keyInfo is a stat's answer. A folder has no size.
type keyInfo struct {
	Key      string `json:"key"`
	Modified string `json:"modified"`
	Size     *int64 `json:"size,omitempty"`
	Terminal bool   `json:"terminal"`
}

// Handler answers the protocol at prefix (LocalPrefix or ClusterPrefix):
// prefix + "/" + the operation, with the operation's method.
func (w *Writer) Handler(prefix string) http.Handler {
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		op, ok := strings.CutPrefix(r.URL.Path, prefix+"/")
		method, known := opMethods[op]
		if !ok || !known {
			wire.WriteError(rw, http.StatusNotFound, codeNotFound, "no such storage operation")
			return
		}
		if r.Method != method {
			rw.Header().Set("Allow", method)
			wire.WriteError(rw, http.StatusMethodNotAllowed, codeMethod, "the operation takes "+method)
			return
		}
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			q = nil // every parameter is then missing: a refusal below
		}
		switch op {
		case "load", "stat", "store", "delete":
			key, ok := one(q, "key")
			if !ok || !units.ValidCaddyKey(key) {
				wire.WriteError(rw, http.StatusBadRequest, codeBadKey, "not a storage key")
				return
			}
			switch op {
			case "load":
				w.serveLoad(rw, key)
			case "stat":
				w.serveStat(rw, key)
			case "store":
				// Over the cluster link a local CA's root is stored only
				// while nothing is there; the writer's own Caddy keeps
				// FileStorage's parity.
				w.serveStore(rw, r, key, prefix == ClusterPrefix && caRoot(key))
			case "delete":
				// Over the cluster link a folder goes only when it is
				// empty here; the writer's own Caddy keeps
				// os.RemoveAll's parity.
				w.serveDelete(rw, key, prefix != ClusterPrefix)
			}
		default:
			name, ok := one(q, "name")
			if !ok || !validName(name) {
				wire.WriteError(rw, http.StatusBadRequest, codeBadKey, "not a lock name")
				return
			}
			token, _ := one(q, "token") // "" matches no lease
			switch op {
			case "lock":
				w.serveLock(rw, name)
			case "refresh":
				answerLease(rw, w.locks.refresh(name, token))
			case "unlock":
				answerLease(rw, w.locks.unlock(name, token))
			}
		}
	})
}

// one is the query's only value of name; a missing or doubled one is none.
func one(q url.Values, name string) (string, bool) {
	vs := q[name]
	if len(vs) != 1 {
		return "", false
	}
	return vs[0], true
}

// validName reports whether name can be a lock's: 1 to 255 bytes of
// 0x21-0x7e, without "/". A name never reaches the disk.
func validName(name string) bool {
	if len(name) < 1 || len(name) > 255 {
		return false
	}
	for i := 0; i < len(name); i++ {
		if c := name[i]; c <= ' ' || c > '~' || c == '/' {
			return false
		}
	}
	return true
}

// failed answers a store or a delete that did not happen: 409 NOT_WRITER
// when the Fence refused it, 409 EXISTS when a follower's store would have
// replaced a local CA's root; otherwise a disk failure, logged by its
// operation and cause alone, answered without either.
func (w *Writer) failed(rw http.ResponseWriter, op string, err error) {
	if errors.Is(err, errFenced) {
		wire.WriteError(rw, http.StatusConflict, codeNotWriter, "only the writer stores Caddy's keys")
		return
	}
	if errors.Is(err, errExists) {
		wire.WriteError(rw, http.StatusConflict, codeExists, "the writer holds that key of the cluster's own CA; a follower never replaces it")
		return
	}
	w.o.Logger.Error("cluster: Caddy's storage failed on the writer's disk", "op", op, "cause", cause(err))
	wire.WriteError(rw, http.StatusInternalServerError, codeInternal, "the storage operation failed")
}

func noValue(rw http.ResponseWriter) {
	wire.WriteError(rw, http.StatusNotFound, codeNotFound, "no value at that key")
}

func (w *Writer) serveLoad(rw http.ResponseWriter, key string) {
	f, fi, err := w.open(key)
	if errors.Is(err, errNoValue) {
		noValue(rw)
		return
	}
	if err != nil {
		w.failed(rw, "load", err)
		return
	}
	defer f.Close()
	rw.Header().Set("Content-Type", "application/octet-stream")
	rw.Header().Set("Cache-Control", "no-store")
	rw.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	if _, err := io.Copy(rw, f); err != nil {
		// The answer began: it must not look whole.
		panic(http.ErrAbortHandler)
	}
}

func (w *Writer) serveStat(rw http.ResponseWriter, key string) {
	fi, err := w.stat(key)
	if errors.Is(err, errNoValue) {
		noValue(rw)
		return
	}
	if err != nil {
		w.failed(rw, "stat", err)
		return
	}
	info := keyInfo{Key: key, Modified: fi.ModTime().UTC().Format(time.RFC3339Nano), Terminal: !fi.IsDir()}
	if info.Terminal {
		size := fi.Size()
		info.Size = &size
	}
	writeJSON(rw, http.StatusOK, info)
}

// serveStore stores the request's value at key; with noReplace, only
// while nothing is there.
func (w *Writer) serveStore(rw http.ResponseWriter, r *http.Request, key string, noReplace bool) {
	if r.ContentLength > maxValue {
		wire.WriteError(rw, http.StatusRequestEntityTooLarge, codeTooLarge, "a value is at most 4 MiB")
		return
	}
	value, err := io.ReadAll(http.MaxBytesReader(rw, r.Body, maxValue))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			wire.WriteError(rw, http.StatusRequestEntityTooLarge, codeTooLarge, "a value is at most 4 MiB")
			return
		}
		wire.WriteError(rw, http.StatusServiceUnavailable, codeIncompleteBody, "the value did not arrive whole; send it again")
		return
	}
	if err := w.store(key, value, noReplace); err != nil {
		w.failed(rw, "store", err)
		return
	}
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(http.StatusNoContent)
}

func (w *Writer) serveDelete(rw http.ResponseWriter, key string, tree bool) {
	kept, err := w.delete(key, tree)
	if err != nil {
		w.failed(rw, "delete", err)
		return
	}
	if kept {
		w.keptFolder()
	}
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(http.StatusNoContent)
}

// keptLogEvery is how often, at most, the kept folder deletes are logged.
const keptLogEvery = time.Minute

// keptFolder counts a follower's folder delete the writer kept and, at most
// once a minute, logs the count since the last line at Info: never a key.
func (w *Writer) keptFolder() {
	w.keptMu.Lock()
	w.kept++
	now := w.o.Now()
	if !w.keptLogged.IsZero() && !now.Before(w.keptLogged) && now.Sub(w.keptLogged) < keptLogEvery {
		w.keptMu.Unlock()
		return
	}
	n := w.kept
	w.kept, w.keptLogged = 0, now
	w.keptMu.Unlock()
	w.o.Logger.Info("cluster: a follower asked to remove folders of Caddy's storage that are not empty on the writer; they were kept", "count", n)
}

func (w *Writer) serveLock(rw http.ResponseWriter, name string) {
	tok, ok := w.locks.lock(name)
	if !ok {
		rw.Header().Set("Retry-After", strconv.Itoa(lockRetryAfter))
		wire.WriteError(rw, http.StatusConflict, codeLocked, "another holder has the lock")
		return
	}
	writeJSON(rw, http.StatusOK, map[string]string{"token": tok})
}

// answerLease answers a refresh or an unlock: 204 when it held, 409
// LOCK_LOST when the token no longer holds the lease.
func answerLease(rw http.ResponseWriter, held bool) {
	if !held {
		wire.WriteError(rw, http.StatusConflict, codeLockLost, "the lock is not held with that token")
		return
	}
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(http.StatusNoContent)
}

func writeJSON(rw http.ResponseWriter, status int, v any) {
	rw.Header().Set("Content-Type", "application/json")
	rw.Header().Set("Cache-Control", "no-store")
	rw.WriteHeader(status)
	json.NewEncoder(rw).Encode(v)
}
