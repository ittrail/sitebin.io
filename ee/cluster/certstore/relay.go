//go:build ee

package certstore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/wire"
)

// Caller sends a request whose URL carries a cluster path and query to the
// cluster's current writer, over the cluster link, and returns the writer's
// answer in this node's cluster protocol.
type Caller interface {
	DoWriter(req *http.Request) (*http.Response, error)
}

// relayTimeout bounds one relayed request, the writer's whole answer
// included: as long as the cluster listener gives a request to arrive.
const relayTimeout = 30 * time.Second

// relayLogEvery is how often, at most, a relay logs its failures.
const relayLogEvery = time.Minute

// maxRefusalBody bounds how much of a 409 the relay reads to tell the
// protocol's own (LOCKED, LOCK_LOST, EXISTS) from a node's refusal; the
// protocol's are far smaller.
const maxRefusalBody = 16 << 10

// The classes of a relay's failures, the only thing its log line names.
const (
	failUnreachable = "unreachable" // the writer could not be reached, or did not speak this protocol
	failTimeout     = "timeout"     // the writer did not answer within relayTimeout
	failRefused     = "refused"     // the writer's node refused the request (its peer gate, NOT_WRITER)
)

// relayedHeaders are the writer's answer headers a relay passes on; the
// cluster's own (the protocol, Connection) stay on the link.
var relayedHeaders = []string{"Content-Type", "Cache-Control", "Retry-After", "Allow"}

// NewRelay is a follower's LocalPrefix, relayed to the writer's
// ClusterPrefix as is: the same operation, method, query and value, and
// the writer's answer back. Only the protocol's operations are relayed, and
// a value over 4 MiB is refused before anything is sent. A writer that
// does not answer, and a refusal of the writer's node that is not the
// protocol's (its peer gate's 401 or 403, a 409 other than LOCKED,
// LOCK_LOST or EXISTS), is 503 NOT_READY, which says nothing of why: the
// module only ever meets the protocol's answers. Its failures are
// logged to log by class and count, at most once a minute. Nothing is
// ever written on the follower.
func NewRelay(c Caller, log *slog.Logger) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return &relay{c: c, log: log, now: time.Now, failures: map[string]int{}}
}

type relay struct {
	c   Caller
	log *slog.Logger
	now func() time.Time // tests set it before the relay serves

	mu       sync.Mutex
	failures map[string]int // since the last line, by class
	logged   time.Time      // when the last line was written
}

func (rl *relay) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	op, ok := strings.CutPrefix(r.URL.Path, LocalPrefix+"/")
	if _, known := opMethods[op]; !ok || !known {
		wire.WriteError(w, http.StatusNotFound, codeNotFound, "no such storage operation")
		return
	}
	if r.ContentLength > maxValue {
		wire.WriteError(w, http.StatusRequestEntityTooLarge, codeTooLarge, "a value is at most 4 MiB")
		return
	}
	value, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxValue))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			wire.WriteError(w, http.StatusRequestEntityTooLarge, codeTooLarge, "a value is at most 4 MiB")
			return
		}
		wire.WriteError(w, http.StatusServiceUnavailable, codeIncompleteBody, "the value did not arrive whole; send it again")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), relayTimeout)
	defer cancel()
	target := ClusterPrefix + "/" + op
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	var body io.Reader
	if len(value) > 0 {
		body = bytes.NewReader(value)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, target, body)
	if err != nil {
		wire.WriteError(w, http.StatusBadRequest, codeBadKey, "not a storage request")
		return
	}
	if len(value) > 0 {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := rl.c.DoWriter(req)
	if err != nil {
		// A request the local Caddy gave up on is not the writer's failure.
		if r.Context().Err() == nil {
			class := failUnreachable
			if errors.Is(err, context.DeadlineExceeded) {
				class = failTimeout
			}
			rl.failed(class)
		}
		notReady(w)
		return
	}
	defer resp.Body.Close()
	var answer []byte // a 409's body, read to tell whose it is
	switch resp.StatusCode {
	case http.StatusUnauthorized, http.StatusForbidden:
		rl.failed(failRefused)
		notReady(w)
		return
	case http.StatusConflict:
		b, err := io.ReadAll(io.LimitReader(resp.Body, maxRefusalBody+1))
		if err != nil {
			rl.failed(failUnreachable)
			notReady(w)
			return
		}
		if code := wireCode(b); len(b) > maxRefusalBody || code != codeLocked && code != codeLockLost && code != codeExists {
			rl.failed(failRefused)
			notReady(w)
			return
		}
		answer = b
	}
	for _, h := range relayedHeaders {
		if v := resp.Header.Get(h); v != "" {
			w.Header().Set(h, v)
		}
	}
	if answer != nil {
		w.Header().Set("Content-Length", strconv.Itoa(len(answer)))
		w.WriteHeader(resp.StatusCode)
		w.Write(answer)
		return
	}
	if resp.ContentLength >= 0 {
		w.Header().Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	w.WriteHeader(resp.StatusCode)
	if _, err := io.Copy(w, resp.Body); err != nil {
		// The answer began: it must not look whole.
		panic(http.ErrAbortHandler)
	}
}

// notReady is the relay's answer when the writer did not give one of the
// protocol's.
func notReady(w http.ResponseWriter) {
	wire.WriteError(w, http.StatusServiceUnavailable, codeNotReady, "the writer did not answer; try again")
}

// wireCode is the cluster error code of an answer's body, "" for one that
// is not the cluster's error shape.
func wireCode(b []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(b, &e) != nil {
		return ""
	}
	return e.Error
}

// failed counts a failure of class and, at most once a minute, logs the
// failures since the last line by class: never a key, a name, a token, an
// error's text or anything else of a request.
func (rl *relay) failed(class string) {
	rl.mu.Lock()
	rl.failures[class]++
	now := rl.now()
	if !rl.logged.IsZero() && !now.Before(rl.logged) && now.Sub(rl.logged) < relayLogEvery {
		rl.mu.Unlock()
		return
	}
	f := rl.failures
	rl.failures, rl.logged = map[string]int{}, now
	rl.mu.Unlock()
	rl.log.Warn("cluster: Caddy's storage requests could not be relayed to the writer; they were answered 503",
		failUnreachable, f[failUnreachable], failTimeout, f[failTimeout], failRefused, f[failRefused])
}
