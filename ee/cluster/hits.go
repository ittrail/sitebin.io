//go:build ee

package cluster

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/ext"
)

// Followers' statistics over the cluster link: a follower's hits
// queue sends its batches to the writer's hits route and asks the writer's
// salt route for the day's salt; the writer hands both to the host the
// provider attached (ext.HitsHost). A batch is bytes here: this package
// never reads one, and neither a batch nor a salt is ever logged, put in an
// error or written to disk.

const (
	HitsPath = "/cluster/v1/hits" // POST: a follower's batch, to the writer
	SaltPath = "/cluster/v1/salt" // GET ?date=YYYY-MM-DD: the writer's salt of the day
	// maxHitsBody is the most of a batch the writer reads, and the most
	// SendHits sends: one bound for both ends.
	maxHitsBody = 4 << 20
	// saltSize is a salt's size; the salt route answers no other.
	saltSize = 32
	// saltDateLayout is a salt date's one spelling.
	saltDateLayout = "2006-01-02"
)

// The hits and salt routes' own answers, in the cluster's wire error format.
const (
	codeNotWriter      = "NOT_WRITER"      // the cluster's code, status 409
	codeTooLarge       = "TOO_LARGE"       // status 413
	codeBadRequest     = "BAD_REQUEST"     // status 400: the host refused the batch (ext.ErrBadBatch), and nothing else
	codeIncompleteBody = "INCOMPLETE_BODY" // status 503: the batch's body did not arrive whole; the follower sends it again
	codeNoSalt         = "NO_SALT"         // status 404
	codeInternal       = "INTERNAL"        // status 500
)

var _ ext.ClusterHits = (*Node)(nil)

var (
	// errNotASalt is HitsSalt's answer for a 200 that is not saltSize bytes.
	errNotASalt = errors.New("cluster: the writer's salt answer is not a salt")
	// errBatchTooLarge is SendHits's refusal of a batch over maxHitsBody,
	// before anything is sent: the writer would refuse those bytes every
	// time, so the caller drops them (ext.ErrBadBatch).
	errBatchTooLarge = fmt.Errorf("%w: the batch is over 4 MiB, the writer's bound", ext.ErrBadBatch)
)

// hitsHost holds what AttachHits was handed.
type hitsHost struct{ h ext.HitsHost }

// AttachHits hands the writer's hits and salt routes the host's side of
// followers' statistics; until then both answer 503 NOT_READY. The provider
// calls it from Init, on the writer only: a follower answers both routes 409
// NOT_WRITER whatever it holds.
func (n *Node) AttachHits(h ext.HitsHost) {
	if h != nil {
		n.hits.Store(&hitsHost{h})
	}
}

// hitsHostFor is the host a writer's statistics route hands to, after the
// routes' common refusals: 409 NOT_WRITER on a node that is not the writer
// now, 503 NOT_READY while it hands over (Writer false: the follower keeps
// the batch and retries) and before AttachHits. Nil when it refused.
func (n *Node) hitsHostFor(w http.ResponseWriter, r *http.Request) ext.HitsHost {
	if !n.writerNow() {
		n.refuse(w, r, http.StatusConflict, codeNotWriter, "only the writer takes statistics")
		return nil
	}
	if !n.Writer() {
		n.refuse(w, r, http.StatusServiceUnavailable, codeNotReady, "a switchover is running on this node")
		return nil
	}
	hh := n.hits.Load()
	if hh == nil {
		n.refuse(w, r, http.StatusServiceUnavailable, codeNotReady, "this node does not take statistics yet")
		return nil
	}
	return hh.h
}

// serveHits is the hits route, behind the peer gate: a follower's batch, read
// up to maxHitsBody, handed to the host with the follower's node id. 204 the
// host holds it; 400 BAD_REQUEST it refused it (ext.ErrBadBatch), which the
// follower drops; 500 INTERNAL it failed otherwise, which the follower
// retries. A body that did not arrive whole is a transport failure, 503
// INCOMPLETE_BODY, which the follower retries with the same (boot, seq): the
// host applies a batch once. The cluster listener's
// whole-request ReadTimeout stays in force.
func (n *Node) serveHits(w http.ResponseWriter, r *http.Request) {
	h := n.hitsHostFor(w, r)
	if h == nil {
		return
	}
	if r.ContentLength > maxHitsBody {
		n.refuse(w, r, http.StatusRequestEntityTooLarge, codeTooLarge, "a statistics batch is at most 4 MiB")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxHitsBody))
	if err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			n.refuse(w, r, http.StatusRequestEntityTooLarge, codeTooLarge, "a statistics batch is at most 4 MiB")
			return
		}
		n.refuse(w, r, http.StatusServiceUnavailable, codeIncompleteBody, "the statistics batch did not arrive whole; send it again")
		return
	}
	e, _ := PeerFrom(r.Context())
	// The host's error is never logged or answered: a refusal's reason may
	// quote the batch.
	switch err := h.AcceptHits(e.ID, body); {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, ext.ErrBadBatch):
		n.o.Logger.Debug("cluster: a follower's statistics batch was refused", "peer", e.Name, "bytes", len(body))
		writeError(w, http.StatusBadRequest, codeBadRequest, "the writer refused the statistics batch")
	default:
		n.o.Logger.Warn("cluster: a follower's statistics batch could not be applied", "peer", e.Name, "bytes", len(body))
		writeError(w, http.StatusInternalServerError, codeInternal, "the statistics batch could not be applied")
	}
}

// serveSalt is the salt route, behind the peer gate: the host's salt of the
// date the query names, as saltSize bytes of application/octet-stream, never
// cached. 404 NO_SALT for a date that is not YYYY-MM-DD or not UTC
// yesterday, today or tomorrow by this node's clock, before the host is
// asked (saltDateNow: the window holds whatever the host does), and for one
// the host makes no salt for (an error wrapping analytics.ErrNoSalt); 500
// INTERNAL when it failed otherwise or answered something that is not a
// salt.
func (n *Node) serveSalt(w http.ResponseWriter, r *http.Request) {
	h := n.hitsHostFor(w, r)
	if h == nil {
		return
	}
	date := r.URL.Query().Get("date")
	if !saltDateNow(date, n.o.Now()) {
		writeError(w, http.StatusNotFound, codeNoSalt, "the writer makes no salt for that date")
		return
	}
	e, _ := PeerFrom(r.Context())
	salt, err := h.Salt(date)
	switch {
	case errors.Is(err, analytics.ErrNoSalt):
		writeError(w, http.StatusNotFound, codeNoSalt, "the writer makes no salt for that date")
		return
	case err != nil:
		n.o.Logger.Warn("cluster: the day's salt could not be had for a follower", "peer", e.Name, "error", err)
		writeError(w, http.StatusInternalServerError, codeInternal, "the salt could not be had")
		return
	case len(salt) != saltSize:
		n.o.Logger.Error("cluster: the host's salt is not a salt; none is handed out", "peer", e.Name, "bytes", len(salt))
		writeError(w, http.StatusInternalServerError, codeInternal, "the salt could not be had")
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Length", strconv.Itoa(saltSize))
	w.Write(salt)
}

// saltDateNow reports whether date is spelled YYYY-MM-DD and is UTC
// yesterday, today or tomorrow at now: the dates a site's local day can be
// now, the only ones a follower is handed a salt for.
func saltDateNow(date string, now time.Time) bool {
	if t, err := time.Parse(saltDateLayout, date); err != nil || t.Format(saltDateLayout) != date {
		return false
	}
	now = now.UTC()
	for _, d := range []int{-1, 0, 1} {
		if now.AddDate(0, 0, d).Format(saltDateLayout) == date {
			return true
		}
	}
	return false
}

// HitsSalt asks the writer for its salt of date (ext.ClusterHits). Only an
// answer of exactly saltSize bytes is one; the salt is held nowhere here.
// The writer's refusals are *PeerError: NO_SALT for a date it makes no salt
// for, NOT_READY before its host is attached, NOT_WRITER from a node that is
// not the writer.
func (n *Node) HitsSalt(ctx context.Context, date string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, SaltPath+"?"+url.Values{"date": {date}}.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := writerCaller{n}.DoWriter(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, wire.DecodePeerError(resp)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, saltSize+1))
	if err != nil {
		return nil, err
	}
	if len(b) != saltSize {
		clear(b)
		return nil, errNotASalt
	}
	return b, nil
}

// SendHits sends a batch to the writer (ext.ClusterHits): nil when the
// writer holds it (a 2xx), an error wrapping ext.ErrBadBatch when it
// refused it (a 400), which the caller drops; any other error is worth
// sending the same batch again. A batch over maxHitsBody, which the writer
// would refuse every time, is refused here before anything is dialed, with
// an error wrapping ext.ErrBadBatch.
func (n *Node) SendHits(ctx context.Context, batch []byte) error {
	if len(batch) > maxHitsBody {
		return errBatchTooLarge
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, HitsPath, bytes.NewReader(batch))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	resp, err := writerCaller{n}.DoWriter(req)
	if err != nil {
		return err
	}
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		// Read to its end, so the connection is used again.
		io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
		resp.Body.Close()
		return nil
	case resp.StatusCode == http.StatusBadRequest:
		return fmt.Errorf("%w: %w", ext.ErrBadBatch, wire.DecodePeerError(resp))
	}
	return wire.DecodePeerError(resp)
}
