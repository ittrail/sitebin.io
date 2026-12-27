//go:build ee

package repl

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/delta"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/fsx"
	"github.com/ittrail/sitebin.io/internal/store"
)

// Applying a unit. Every file that differs is fetched first into a scratch
// folder of this node's staging (whole, or as a delta against the local
// copy), verified against the writer's SHA-256 trailer, and only then staged
// and committed: a unit is staged right before its commit, under the site's
// meta mutex for a site, so a tighten of the same site can commit while the
// site's files are still on their way (the applier stages one unit at a time).
//
// For a site, meta.json and the trust marker never travel as files:
// both sides drop them before the diff, and they move only by the
// plan's strict and final steps.

// metaKind classifies a meta.
type metaKind int

const (
	metaAbsent  metaKind = iota // there is none: the site is gone
	metaKnown                   // it parses and names the site
	metaUnknown                 // anything else: it changes nothing here
)

// classify classifies a writer's meta for site id.
func classify(s *SiteAnswer, id string) (metaKind, store.Meta) {
	if s == nil {
		return metaUnknown, store.Meta{}
	}
	if !s.Exists {
		return metaAbsent, store.Meta{}
	}
	m, err := store.DecodeMeta(s.Meta)
	if err != nil || m.ID != id {
		return metaUnknown, store.Meta{}
	}
	return metaKnown, m
}

// sameSite reports whether two reads of a site's state are the same: the
// same bytes, time, mode and trust, the trust marker's time and mode too.
func sameSite(a, b *SiteAnswer) bool {
	return a != nil && b != nil && a.Exists == b.Exists && bytes.Equal(a.Meta, b.Meta) &&
		a.Mtime == b.Mtime && a.Mode == b.Mode && a.Trusted == b.Trusted &&
		a.TrustMtime == b.TrustMtime && a.TrustMode == b.TrustMode
}

// siteMarker is the trust marker of a site answer as the final step creates
// it, nil for an untrusted site: the marker is an empty file, so its time
// and mode are all of it.
func siteMarker(id string, s *SiteAnswer) *store.Entry {
	if !s.Trusted {
		return nil
	}
	return &store.Entry{Path: "sites/" + id + "/files/" + store.TrustedMarker, Type: store.EntryFile, Mtime: s.TrustMtime, Mode: s.TrustMode}
}

// localSite is a site's meta and trust marker on this node.
type localSite struct {
	kind   metaKind // metaUnknown: there is a meta.json, and it cannot be read or parsed (it is not served)
	meta   store.Meta
	mode   uint32
	marker bool
}

func (f *Follower) readLocal(root *os.Root, id string) localSite {
	var l localSite
	if fi, err := lstatIn(root, "sites/"+id+"/files/"+store.TrustedMarker); err == nil && fi.Mode().IsRegular() {
		l.marker = true
	}
	s, err := readSite(root, id)
	switch {
	case err != nil:
		l.kind = metaUnknown
	case !s.Exists:
		l.kind = metaAbsent
	default:
		l.kind, l.meta = classify(&s, id)
		l.mode = s.Mode
	}
	return l
}

// controlPath: a site's meta.json or trust marker, or below one.
func controlPath(id, p string) bool {
	base := "sites/" + id
	return under(p, base+"/meta.json") || under(p, base+"/files/"+store.TrustedMarker)
}

func under(p, base string) bool { return p == base || strings.HasPrefix(p, base+"/") }

// withoutControl drops the site's meta and trust marker from entries.
func withoutControl(id string, entries []store.Entry) []store.Entry {
	out := make([]store.Entry, 0, len(entries))
	for _, e := range entries {
		if !controlPath(id, e.Path) {
			out = append(out, e)
		}
	}
	return out
}

// markerEntry is the manifest's trust marker as the final step creates it.
func markerEntry(id string, entries []store.Entry) *store.Entry {
	want := "sites/" + id + "/files/" + store.TrustedMarker
	for _, e := range entries {
		if e.Path == want && e.Type == store.EntryFile {
			return &store.Entry{Path: e.Path, Type: store.EntryFile, Mtime: e.Mtime, Mode: e.Mode}
		}
	}
	return nil
}

// metaWrite encodes m for a strict or a non-exact final step, at this node's
// clock.
func (f *Follower) metaWrite(m store.Meta, mode uint32) (*store.MetaWrite, error) {
	b, err := store.EncodeMeta(m)
	if err != nil {
		return nil, err
	}
	if mode == 0 {
		mode = 0o644
	}
	return &store.MetaWrite{Bytes: b, Mtime: f.now().UnixNano(), Mode: mode & 0o777}, nil
}

// between is the test hook for a unit's commit.
func (f *Follower) between(unit string) func(step string) error {
	if f.o.Between == nil {
		return nil
	}
	return func(step string) error { return f.o.Between(unit, step) }
}

// commit stages u, moves the fetched files into the staging and commits p.
func (f *Follower) commit(root *os.Root, u units.Unit, p store.Plan, fs *fetchSet) error {
	st, err := f.app.Stage(u.Name, u.Roots())
	if err != nil {
		return err
	}
	if fs != nil {
		for rel, tmp := range fs.tmp {
			if err := st.Adopt(rel, tmp); err != nil {
				return errors.Join(err, st.Discard())
			}
		}
	}
	err = st.Commit(p, f.between(u.Name))
	if errors.Is(err, store.ErrApplyRefused) {
		f.logEvery("refused:"+u.Name, time.Hour, levelError, "repl: the applier refused a unit's plan; the unit stays pending", "unit", u.Name, "err", errText(err))
	}
	return err
}

// --- fetching ----------------------------------------------------------------------

// fetchSet is a unit's diff against this node: the plan's entries (the
// fetched ones with the stat the writer sent), its deletions, and the
// scratch copies.
type fetchSet struct {
	root     *os.Root
	dir      string            // the scratch folder, "" until a file is fetched
	entries  []store.Entry     // the plan's
	deletes  []string          // the local paths the manifest lacks
	tmp      map[string]string // entry path -> scratch copy
	statDiff bool              // a file changed while it was read, or was not there any more
	partial  bool              // a file that is on the writer is missing from the entries: it grew past its manifest size
	// same: every entry is here exactly as the manifest has it, nothing was
	// fetched and nothing is to go. Such a diff commits nothing.
	same bool
}

func (fs *fetchSet) discard() {
	if fs != nil && fs.dir != "" {
		fs.root.RemoveAll(fs.dir)
	}
}

// errCap: a fetched file ran past its manifest size.
var errCap = errors.New("repl: the file is larger than its manifest says")

// capWriter writes at most max bytes.
type capWriter struct {
	w   io.Writer
	max int64
	n   int64
}

func (c *capWriter) Write(p []byte) (int, error) {
	if c.n+int64(len(p)) > c.max {
		return 0, errCap
	}
	n, err := c.w.Write(p)
	c.n += int64(n)
	return n, err
}

// fetchAll diffs remote (the manifest's entries) against local (this node's
// walk of the unit) and fetches every file that differs. A file is the same
// only when it is a regular file of the same size and mtime here. Any error
// discards what was fetched. grown says what becomes of a file that is larger
// by now than the manifest says: taken as the writer sends it, or left for
// the next round.
func (f *Follower) fetchAll(ctx context.Context, root *os.Root, u units.Unit, remote, local []store.Entry, grown bool) (*fetchSet, error) {
	fs := &fetchSet{root: root, tmp: map[string]string{}, same: true}
	lby := make(map[string]store.Entry, len(local))
	for _, e := range local {
		lby[e.Path] = e
	}
	rset := make(map[string]bool, len(remote))
	for _, e := range remote {
		rset[e.Path] = true
	}
	for _, e := range local {
		if !rset[e.Path] {
			fs.deletes = append(fs.deletes, e.Path)
			fs.same = false
		}
	}
	for _, e := range remote {
		l, ok := lby[e.Path]
		if !ok || l != e {
			fs.same = false
		}
		haveFile := ok && l.Type == store.EntryFile
		if e.Type != store.EntryFile || haveFile && l.Size == e.Size && l.Mtime == e.Mtime {
			fs.entries = append(fs.entries, e)
			continue
		}
		fs.same = false
		if fs.dir == "" {
			if err := f.scratch(root, fs); err != nil {
				return nil, err
			}
		}
		tmp := fs.dir + "/f-" + strconv.Itoa(len(fs.tmp))
		res, err := f.fetchFile(ctx, root, u, e, haveFile, tmp, grown)
		if err != nil {
			fs.discard()
			return nil, fmt.Errorf("fetch %s: %w", e.Path, err)
		}
		if res.skipped {
			// Gone, or grown past its manifest size: this round leaves the
			// local copy as it is (it is not deleted), and the unit stays
			// dirty.
			fs.statDiff = true
			fs.partial = fs.partial || !res.gone
			continue
		}
		fs.entries = append(fs.entries, res.entry)
		fs.tmp[e.Path] = tmp
		fs.statDiff = fs.statDiff || res.changed
	}
	return fs, nil
}

// scratch makes the unit's scratch folder below the staging. Its name never
// matches a staging the applier owns, and the applier's Resume removes it
// after a crash (it holds no plan).
func (f *Follower) scratch(root *os.Root, fs *fetchSet) error {
	if err := root.MkdirAll(units.StagingDir, 0o700); err != nil {
		return err
	}
	var rnd [8]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return err
	}
	dir := units.StagingDir + "/fetch-" + hex.EncodeToString(rnd[:])
	if err := root.Mkdir(dir, 0o700); err != nil {
		return err
	}
	fs.dir = dir
	return nil
}

type fetchResult struct {
	entry   store.Entry // as the writer sent it
	changed bool        // the stat differs from the manifest's, or it changed while read
	skipped bool        // not there any more, or larger than the manifest says
	gone    bool        // skipped because it is not there any more
}

// fetchFile fetches e into tmp: as a delta when the local file is regular
// and both sizes are at least delta.Large, else whole (also when the delta
// fails). The copy is bounded by the manifest's size (with grown, by the size
// the writer announces when it is larger), verified against the
// writer's SHA-256 trailer, and synced before it is handed back, so the
// commit under a site's meta mutex has little left to flush.
func (f *Follower) fetchFile(ctx context.Context, root *os.Root, u units.Unit, e store.Entry, haveLocal bool, tmp string, grown bool) (fetchResult, error) {
	out, err := root.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fetchResult{}, err
	}
	defer out.Close()
	res, err := func() (fetchResult, error) {
		if haveLocal && e.Size >= delta.Large {
			res, ok, err := f.fetchDelta(ctx, root, u, e, out, grown)
			if ok || err != nil {
				return res, err
			}
			if _, err := out.Seek(0, io.SeekStart); err != nil {
				return fetchResult{}, err
			}
			if err := out.Truncate(0); err != nil {
				return fetchResult{}, err
			}
		}
		return f.fetchWhole(ctx, u, e, out, grown)
	}()
	if err == nil && !res.skipped {
		err = out.Sync()
	}
	return res, err
}

// The bounds of one file or delta stream, the follower's own: it is
// cancelled after streamIdle without a byte and after streamMax in all,
// whatever the Caller's transport does.
const (
	defaultStreamIdle = 2 * time.Minute
	defaultStreamMax  = 30 * time.Minute
)

// watchdog bounds one stream.
type watchdog struct {
	ctx    context.Context
	cancel context.CancelFunc
	idle   *time.Timer
	d      time.Duration
}

func (f *Follower) watch(ctx context.Context) *watchdog {
	cctx, cancel := context.WithTimeout(ctx, f.streamMax)
	return &watchdog{ctx: cctx, cancel: cancel, d: f.streamIdle, idle: time.AfterFunc(f.streamIdle, cancel)}
}

func (w *watchdog) stop() {
	w.idle.Stop()
	w.cancel()
}

// body watches rc: every read that brings bytes restarts the idle clock,
// and rc is closed when the watchdog fires, so a body that ignores its
// request's context still ends.
func (w *watchdog) body(rc io.ReadCloser) io.ReadCloser {
	return &watchedBody{rc: rc, w: w, unhook: context.AfterFunc(w.ctx, func() { rc.Close() })}
}

type watchedBody struct {
	rc     io.ReadCloser
	w      *watchdog
	unhook func() bool
}

func (b *watchedBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if n > 0 {
		b.w.idle.Reset(b.w.d)
	}
	if err != nil && err != io.EOF && b.w.ctx.Err() != nil {
		err = fmt.Errorf("repl: a stream stalled or ran too long: %w", b.w.ctx.Err())
	}
	return n, err
}

func (b *watchedBody) Close() error {
	b.unhook()
	return b.rc.Close()
}

// stream sends one file or delta request of unit, each attempt under a
// watchdog of its own: a BUSY answer is waited out (do's rule, a *busyError
// in the fast lane) between attempts. The waits and the stream together stay
// inside streamMax. The response's body is watched; stop releases
// the watchdogs once the body is done with.
func (f *Follower) stream(ctx context.Context, method, path string, q url.Values, body []byte, unit string) (resp *http.Response, stop func(), err error) {
	all, cancel := context.WithTimeout(ctx, f.streamMax)
	bw := f.busyWaiter(path, unit)
	for {
		w := f.watch(all)
		resp, err = f.send(w.ctx, method, path, q, body)
		if err != nil {
			w.stop()
			cancel()
			return nil, nil, err
		}
		wait, busy := busyAnswer(resp)
		if !busy {
			resp.Body = w.body(resp.Body)
			return resp, func() { resp.Body.Close(); w.stop(); cancel() }, nil
		}
		w.stop()
		if err := bw.wait(all, wait); err != nil {
			cancel()
			return nil, nil, err
		}
	}
}

// sizeCap is how much of a file is taken: what the manifest says, or with
// grown what the writer announces when that is more.
func sizeCap(e store.Entry, hdr stat, grown bool) int64 {
	if grown {
		return max(e.Size, hdr.size)
	}
	return e.Size
}

// fetchWhole GETs the file.
func (f *Follower) fetchWhole(ctx context.Context, u units.Unit, e store.Entry, out io.Writer, grown bool) (fetchResult, error) {
	resp, stop, err := f.stream(ctx, http.MethodGet, FilePath, url.Values{"unit": {u.Name}, "path": {e.Path}}, nil, u.Name)
	if err != nil {
		return fetchResult{}, err
	}
	defer stop()
	if resp.StatusCode == http.StatusNotFound {
		return fetchResult{skipped: true, gone: true}, nil
	}
	if resp.StatusCode != http.StatusOK {
		return fetchResult{}, wire.DecodePeerError(resp)
	}
	hdr, err := parseStat(resp)
	if err != nil {
		return fetchResult{}, err
	}
	h := sha256.New()
	cw := &capWriter{w: out, max: sizeCap(e, hdr, grown)}
	if _, err := io.Copy(io.MultiWriter(cw, h), resp.Body); err != nil {
		if errors.Is(err, errCap) {
			return fetchResult{skipped: true}, nil
		}
		return fetchResult{}, err
	}
	var sum [32]byte
	h.Sum(sum[:0])
	return verified(resp, e, hdr, sum, cw.n)
}

// fetchDelta POSTs the local copy's signature and patches it. ok is false
// when no delta can be asked for (no basis, a signature that does not fit, or
// a writer that refuses it) or when the delta failed (a Patch error, a
// result the trailer does not prove): the caller then fetches the file
// whole. Only an end of ctx is an error here.
func (f *Follower) fetchDelta(ctx context.Context, root *os.Root, u units.Unit, e store.Entry, out io.Writer, grown bool) (fetchResult, bool, error) {
	basis, fi, err := fsx.OpenRegular(root, e.Path)
	if err != nil {
		return fetchResult{}, false, nil
	}
	defer basis.Close()
	size := fi.Size()
	if size < delta.Large {
		return fetchResult{}, false, nil
	}
	// The signature covers what Sign read; Patch rebuilds against exactly
	// that many bytes, signed with BlockSize of that size.
	cr := &countReader{r: io.NewSectionReader(basis, 0, size+1)}
	sig, err := delta.Sign(cr, delta.BlockSize(size))
	if err != nil || cr.n != size {
		return fetchResult{}, false, nil
	}
	sb, err := sig.MarshalBinary()
	if err != nil {
		// A signature MarshalBinary will not carry (one the writer would
		// refuse as implausible): the file is sent whole.
		return fetchResult{}, false, nil
	}
	body, err := json.Marshal(DeltaRequest{Unit: u.Name, Path: store.RawPath(e.Path), Signature: sb})
	if err != nil || len(body) > MaxDeltaRequest {
		return fetchResult{}, false, nil
	}
	resp, stop, err := f.stream(ctx, http.MethodPost, DeltaPath, nil, body, u.Name)
	if err != nil {
		return fetchResult{}, false, err
	}
	defer stop()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return fetchResult{skipped: true, gone: true}, true, nil
	case http.StatusBadRequest:
		return fetchResult{}, false, nil
	default:
		return fetchResult{}, false, wire.DecodePeerError(resp)
	}
	hdr, err := parseStat(resp)
	if err != nil {
		return fetchResult{}, false, err
	}
	cw := &capWriter{w: out, max: sizeCap(e, hdr, grown)}
	sum, n, err := delta.Patch(basis, size, resp.Body, cw)
	if errors.Is(err, errCap) {
		return fetchResult{skipped: true}, true, nil
	}
	if err == nil {
		// The ops ended; the body's end is what carries the trailers.
		_, err = io.Copy(io.Discard, io.LimitReader(resp.Body, 1))
	}
	var res fetchResult
	if err == nil {
		res, err = verified(resp, e, hdr, sum, n)
	}
	if err != nil {
		if ctx.Err() != nil {
			return fetchResult{}, false, ctx.Err()
		}
		// A delta that failed (a defect in it, or a broken stream) never
		// stalls the unit: the file is fetched whole.
		f.logEvery("delta:"+u.Name, time.Hour, levelWarn, "repl: a delta failed; the file is fetched whole", "unit", u.Name, "err", errText(err))
		return fetchResult{}, false, nil
	}
	return res, true, nil
}

// stat is a file answer's headers.
type stat struct {
	size, mtime int64
	mode        uint32
}

func parseStat(resp *http.Response) (stat, error) {
	size, err1 := strconv.ParseInt(resp.Header.Get(HeaderSize), 10, 64)
	mtime, err2 := strconv.ParseInt(resp.Header.Get(HeaderMtime), 10, 64)
	mode, err3 := strconv.ParseUint(resp.Header.Get(HeaderMode), 10, 32)
	if err1 != nil || err2 != nil || err3 != nil || size < 0 || mode&^0o777 != 0 {
		return stat{}, errors.New("repl: a file answer without a usable stat")
	}
	return stat{size: size, mtime: mtime, mode: uint32(mode)}, nil
}

// verified checks the trailer and builds the entry as the writer sent it. A
// missing or empty trailer is a failure: the body did not end as the
// writer ends a good one.
func verified(resp *http.Response, e store.Entry, hdr stat, sum [32]byte, n int64) (fetchResult, error) {
	got := resp.Trailer.Get(TrailerSHA)
	if got == "" {
		return fetchResult{}, errors.New("repl: a file answer without its checksum trailer")
	}
	if !strings.EqualFold(got, hex.EncodeToString(sum[:])) {
		return fetchResult{}, errors.New("repl: a file answer whose checksum does not match")
	}
	changed := resp.Trailer.Get(TrailerChanged) != "false" ||
		hdr.size != e.Size || hdr.mtime != e.Mtime || hdr.mode != e.Mode || n != hdr.size
	return fetchResult{
		entry:   store.Entry{Path: e.Path, Type: store.EntryFile, Size: n, Mtime: hdr.mtime, Mode: hdr.mode},
		changed: changed,
	}, nil
}

// --- a unit in full ------------------------------------------------------------------

// applyUnit applies a unit that is no site: the manifest's entries, the
// fetched files, and the deletion of every local path the manifest lacks.
func (f *Follower) applyUnit(ctx context.Context, u units.Unit) outcome {
	if f.holding() {
		return outcome{err: errHold}
	}
	ma, err := f.manifest(ctx, u)
	if err != nil {
		return outcome{err: err}
	}
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return outcome{err: err}
	}
	defer root.Close()
	now := f.now()
	local, err := store.WalkUnit(root, u.Name, u.Roots(), units.SkipAt(now))
	if err != nil {
		return outcome{err: err}
	}
	// A salt past its life at this node's clock is never fetched, not
	// even into scratch: it leaves the entries and, should a copy be here,
	// joins the deletions. The unit then differs from the writer's until the
	// writer prunes too.
	remote := make([]store.Entry, 0, len(ma.Entries))
	var expired []string
	for _, e := range ma.Entries {
		if analytics.SaltPathExpired(e.Path, now) {
			expired = append(expired, e.Path)
			continue
		}
		remote = append(remote, e)
	}
	fs, err := f.fetchAll(ctx, root, u, remote, local.Entries, false)
	if err != nil {
		return outcome{err: err}
	}
	defer fs.discard()
	fs.deletes = append(fs.deletes, expired...)
	if u.Kind == units.ClusterID || u.Kind == units.ClusterCA {
		if err := f.checkClusterUnit(root, u, ma.Entries, fs); err != nil {
			f.logEvery("foreign:"+u.Name, time.Hour, levelError, "repl: the writer's copy of a cluster unit is not this cluster's; it is never applied", "unit", u.Name, "err", errText(err))
			return outcome{err: err}
		}
	}
	if u.Kind == units.Secret {
		// After every round of the secret unit, committed, failed or
		// with nothing to commit, this node's .secret is compared with the
		// secret the process loaded. So a commit that failed after it put
		// the new bytes in place still ends the node, at once or at the
		// next round (whose diff is then empty); and a refetch of the same
		// bytes (a touch, a restore) never does.
		defer f.secretRound(root)
	}
	if fs.same && len(expired) == 0 {
		return outcome{} // nothing differs: no plan, no sync
	}
	if err := f.commit(root, u, store.Plan{Unit: u.Name, Entries: fs.entries, Delete: fs.deletes}, fs); err != nil {
		return outcome{err: err}
	}
	return outcome{dirty: fs.statDiff, unequal: len(expired) > 0}
}

// secretRound calls SecretChanged when this node's .secret is not the
// secret the process loaded (LoadedSecret): other bytes, none, or a copy
// that cannot be read. Before the process loaded one (the initial sync)
// it does nothing. Later rounds call it again until the node has ended;
// after the restart the two are the same, so one change ends a node once.
func (f *Follower) secretRound(root *os.Root) {
	if f.o.SecretChanged == nil || f.o.LoadedSecret == nil {
		return
	}
	loaded, ok := f.o.LoadedSecret()
	if !ok {
		return
	}
	if !readSecret(root).same(secretCopy{b: loaded}) {
		f.o.SecretChanged()
	}
}

// secretFile is the instance secret the secret unit holds.
const secretFile = ".secret"

// secretCopy is this node's .secret as read at one moment: its bytes, or
// that there is none, or that it could not be read (unknown).
type secretCopy struct {
	b       []byte
	absent  bool
	unknown bool
}

// readSecret reads this node's .secret. Anything but a regular file read
// whole, or a file that is not there, is unknown.
func readSecret(root *os.Root) secretCopy {
	fl, _, err := fsx.OpenRegular(root, secretFile)
	if errors.Is(err, os.ErrNotExist) {
		return secretCopy{absent: true}
	}
	if err != nil {
		return secretCopy{unknown: true}
	}
	defer fl.Close()
	b, err := io.ReadAll(io.LimitReader(fl, maxClusterFile+1))
	if err != nil || len(b) > maxClusterFile {
		return secretCopy{unknown: true}
	}
	return secretCopy{b: b}
}

// same reports whether two copies are the same secret: the same bytes, or
// none both times. A read that could not tell is never the same: a node
// that cannot know whether its secret changed ends to start again.
func (c secretCopy) same(o secretCopy) bool {
	if c.unknown || o.unknown {
		return false
	}
	return c.absent == o.absent && bytes.Equal(c.b, o.b)
}

// maxClusterFile bounds a cluster id, certificate or key read for the check.
const maxClusterFile = 1 << 16

// content reads a file of the unit as it will be after the commit: the
// fetched copy, or the local file the manifest found equal.
func (fs *fetchSet) content(rel string) ([]byte, error) {
	p := rel
	if tmp, ok := fs.tmp[rel]; ok {
		p = tmp
	}
	fl, _, err := fsx.OpenRegular(fs.root, p)
	if err != nil {
		return nil, err
	}
	defer fl.Close()
	b, err := io.ReadAll(io.LimitReader(fl, maxClusterFile+1))
	if err == nil && len(b) > maxClusterFile {
		err = errors.New("too large")
	}
	return b, err
}

// checkClusterUnit refuses a cluster-id that names another cluster, and a
// cluster-ca whose certificate is not this cluster's or whose key does not
// match its certificate. A writer without them is refused too: they are
// never deleted here. A refusal is errForeign, persistent; a local
// read of the copy that fails is not.
func (f *Follower) checkClusterUnit(root *os.Root, u units.Unit, remote []store.Entry, fs *fetchSet) error {
	has := func(rel string) bool {
		for _, e := range remote {
			if e.Path == rel {
				return e.Type == store.EntryFile
			}
		}
		return false
	}
	foreign := func(why string) error { return fmt.Errorf("%w: %s", errForeign, why) }
	switch u.Kind {
	case units.ClusterID:
		if !has("cluster/id") {
			return foreign("the writer has no cluster id")
		}
		b, err := fs.content("cluster/id")
		if err != nil {
			return err
		}
		if f.o.ClusterID == "" || strings.TrimSpace(string(b)) != f.o.ClusterID {
			return foreign("the cluster id is another cluster's")
		}
	case units.ClusterCA:
		if !has("cluster/ca/ca.crt") || !has("cluster/ca/ca.key") {
			return foreign("the writer's CA certificate or key is missing")
		}
		crt, err := fs.content("cluster/ca/ca.crt")
		if err != nil {
			return err
		}
		cert, err := pki.ParseCert(crt)
		if err != nil {
			return foreign("the CA certificate does not parse")
		}
		if f.o.CAFingerprint == "" || pki.Fingerprint(cert) != f.o.CAFingerprint && (f.o.NewCA == nil || !f.o.NewCA(cert)) {
			return foreign("the CA certificate is another cluster's")
		}
		kb, err := fs.content("cluster/ca/ca.key")
		if err != nil {
			return err
		}
		key, err := pki.ParseKey(kb)
		if err != nil {
			return foreign("the CA key does not parse")
		}
		pub, ok := cert.PublicKey.(*ecdsa.PublicKey)
		if !ok || !pub.Equal(&key.PublicKey) {
			return foreign("the CA key does not match the CA certificate")
		}
	}
	return nil
}

// --- sites ---------------------------------------------------------------------------

// siteDiff is the manifest of a site unit and the fetched difference to this
// node, with meta.json and the trust marker left out of both sides. The
// folders leftOut are dropped from the writer's side only: what this node
// still has of them is in the deletions.
func (f *Follower) siteDiff(ctx context.Context, root *os.Root, u units.Unit, ma ManifestAnswer, leftOut []string, grown bool) (*fetchSet, error) {
	local, err := store.WalkUnit(root, u.Name, u.Roots(), units.SkipAt(f.now()))
	if err != nil {
		return nil, err
	}
	remote := withoutFolders(u.Key, withoutControl(u.Key, ma.Entries), leftOut)
	return f.fetchAll(ctx, root, u, remote, withoutControl(u.Key, local.Entries), grown)
}

// applySite applies a site unit:
//
//  1. g0, the site's generation;
//  2. M, the manifest with the site's state from the same hold;
//  3. the differing files, fetched;
//  4. under the site's meta mutex for the rest: N, the writer's state now
//     (read under the mutex, so it is the newest writer meta any commit of
//     the site has seen), L' and g1;
//  5. an unknown M or N changes nothing, and the unit stays pending;
//  6. the plan, in the applier's order: the strictest meta and the
//     untrust, the files, the deletions, the final meta and the trust.
//
// A container site (L', M and N all known and container mode) commits only
// its files here; its meta goes by the fast lane's meta phase.
//
// The folders left out of the copy (folders.go) are asked for before 3. and
// again under the mutex, right before the commit. A site that is gone on the
// writer, or is no container site there, has nothing to leave out, whatever
// the answer would be.
func (f *Follower) applySite(ctx context.Context, u units.Unit) outcome {
	if f.holding() {
		return outcome{err: errHold}
	}
	id := u.Key
	ss := f.siteState(id)
	ss.mu.Lock()
	g0 := ss.gen
	ss.mu.Unlock()

	cp := &siteCopy{began: f.now()}
	epoch := f.o.Epoch()
	ma, err := f.manifest(ctx, u)
	if err != nil {
		return f.heldBack(ctx, ss, id, err)
	}
	mk, m := classify(ma.Site, id)
	if mk == metaUnknown {
		f.unknownMeta(u)
		return outcome{err: errUnknownMeta} // persistent: nothing changes here
	}
	if mk == metaKnown {
		if cp.LeftOut, err = f.leftOut(id, m.Mode); err != nil {
			return outcome{err: err}
		}
	}
	// A running database's newest log grows all the time: without it hardly
	// a copy would be complete, and whoever waits for one would wait for ever.
	grown := mk == metaKnown && m.Mode == store.ModeContainer && f.folders.Load().applied != nil
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return outcome{err: err}
	}
	defer root.Close()
	fs, err := f.siteDiff(ctx, root, u, ma, cp.LeftOut, grown)
	if err != nil {
		return outcome{err: err}
	}
	defer fs.discard()

	if f.testBeforeSiteLock != nil {
		f.testBeforeSiteLock(id)
	}
	ss.mu.Lock()
	defer ss.mu.Unlock()
	na, err := f.site(ctx, id)
	if err != nil {
		return outcome{err: err}
	}
	nk, n := classify(&na, id)
	if nk == metaUnknown {
		f.unknownMeta(u)
		return outcome{err: errUnknownMeta}
	}
	lp := f.readLocal(root, id)
	g1 := ss.gen
	if mk == metaKnown && nk == metaKnown {
		now, err := f.leftOut(id, n.Mode)
		if err == nil && !slices.Equal(now, cp.LeftOut) {
			err = errLeftOutMoved
		}
		if err == nil && f.o.Epoch() != epoch &&
			(m.Mode == store.ModeContainer || n.Mode == store.ModeContainer || f.folders.Load().applied != nil) {
			err = errWriterMoved
		}
		if err != nil {
			return outcome{err: err}
		}
	}
	cp.Folders, cp.Changing = rootFolders(id, fs.entries), fs.statDiff
	if fs.partial || mk != metaKnown || nk != metaKnown {
		cp = nil // no complete copy of a site that is there
	}

	if mk == metaKnown && nk == metaKnown && lp.kind == metaKnown &&
		m.Mode == store.ModeContainer && n.Mode == store.ModeContainer && lp.meta.Mode == store.ModeContainer {
		// The files phase: the meta is the fast lane's. A file that keeps
		// changing is applied as received (a hot copy) and keeps it dirty.
		if fs.same {
			return outcome{filesOnly: true, copied: cp} // nothing differs: no plan, no sync
		}
		p := store.Plan{Unit: u.Name, Site: id, Entries: fs.entries, Delete: fs.deletes}
		if err := f.commit(root, u, p, fs); err != nil {
			return outcome{err: err}
		}
		return outcome{filesOnly: true, dirty: fs.statDiff, copied: cp}
	}

	p := store.Plan{Unit: u.Name, Site: id, Entries: fs.entries, Delete: fs.deletes}
	p.Untrust = !ma.Site.Trusted || !na.Trusted
	exact := false
	switch {
	case mk == metaAbsent || nk == metaAbsent:
		// The site is gone (or was, at one of the two reads): its meta goes
		// first, then its files; when only one read said so, it is applied
		// again.
		if lp.kind != metaAbsent {
			p.Strict = &store.MetaWrite{Absent: true}
		}
		p.Final = &store.MetaWrite{Absent: true}
		exact = mk == nk
	default:
		exact = sameSite(ma.Site, &na) && !fs.statDiff && g1 == g0
		// The writer's newest meta is the last "new"; this node's never is.
		var s store.Meta
		if lp.kind == metaKnown {
			s1, _ := store.Strictest(lp.meta, m)
			s, _ = store.Strictest(s1, n)
			if !reflect.DeepEqual(s, lp.meta) {
				if p.Strict, err = f.metaWrite(s, lp.mode); err != nil {
					return outcome{err: err}
				}
			}
		} else {
			s, _ = store.Strictest(m, n)
		}
		if exact {
			if ma.Site.Trusted {
				if p.Trust = markerEntry(id, ma.Entries); p.Trust == nil {
					exact = false
				}
			}
		}
		if exact {
			p.Final = &store.MetaWrite{Bytes: ma.Site.Meta, Mtime: ma.Site.Mtime, Mode: ma.Site.Mode}
		} else {
			p.Trust = nil
			if p.Final, err = f.metaWrite(s, na.Mode); err != nil {
				return outcome{err: err}
			}
		}
	}
	err = f.commit(root, u, p, fs)
	ss.gen++
	if err != nil {
		return outcome{err: err}
	}
	return outcome{dirty: !exact || fs.statDiff, copied: cp}
}

// The writer holds a site back until it is ready to be copied
// (Writer.SetSiteReady), and this node cannot answer for the site meanwhile:
// errNotReadyNotHere, it has no usable copy; errNotReadyLeftMode, the site is a
// file site on the writer now, and nobody can tell how old this node's copy is.
var (
	errNotReadyNotHere  = errors.New("repl: the site is not ready to be copied, and this node has no usable copy of it")
	errNotReadyLeftMode = errors.New("repl: the site is not ready to be copied, and it is no longer in container mode")
)

// heldBack is what a site's apply comes to when the writer gave no manifest of
// it for the reason err: err, or one of those two when the writer holds the
// site back. A node that has the container site settles its state without the
// files, and waits for them as long as it takes. Any other has nothing to
// settle: it would be late for as long as the writer holds the site back, which
// may be until an operator acts, and serve no other site either.
//
// After the site left container mode this node's copy stays as it is. One that
// is still in container mode may hold the last copy of the site's database: a
// file site's would be deleted here, or served. One that is a file site already
// may lack what changed on the writer since.
func (f *Follower) heldBack(ctx context.Context, ss *siteState, id string, err error) outcome {
	var pe *wire.PeerError
	if !errors.As(err, &pe) || pe.Code != CodeSiteNotReady {
		return outcome{err: err}
	}
	root, rerr := os.OpenRoot(f.dir)
	if rerr != nil {
		return outcome{err: err}
	}
	defer root.Close()
	ss.mu.Lock()
	here := f.readLocal(root, id).kind == metaKnown
	ss.mu.Unlock()
	if !here {
		return outcome{err: fmt.Errorf("%w: %w", errNotReadyNotHere, err)}
	}
	a, serr := f.site(ctx, id)
	if serr != nil {
		return outcome{err: err}
	}
	kind, n := classify(&a, id)
	if kind == metaKnown && n.Mode != store.ModeContainer {
		return outcome{err: fmt.Errorf("%w: %w", errNotReadyLeftMode, err)}
	}
	return outcome{err: err, waits: kind == metaKnown}
}

// fastSite is a site read of the fast lane, bounded by fastSiteRead: the
// writer answers it under the site's lock, which
// a streamed upload holds while it streams. Past the bound the work is busy,
// a *busyError, and goes back on a timer of fastSiteRetry.
func (f *Follower) fastSite(ctx context.Context, id string) (SiteAnswer, error) {
	sctx, cancel := context.WithTimeout(ctx, fastSiteRead)
	defer cancel()
	a, err := f.site(sctx, id)
	if err != nil && sctx.Err() != nil && ctx.Err() == nil {
		f.log.Debug("repl: the writer's site read ran past its bound; the work goes back on a timer", "unit", store.SiteUnit(id), "after", fastSiteRetry)
		return SiteAnswer{}, &busyError{after: fastSiteRetry}
	}
	return a, err
}

// unknownMeta logs a writer meta that cannot be read, once an hour a unit.
func (f *Follower) unknownMeta(u units.Unit) {
	f.logEvery("unknown:"+u.Name, time.Hour, levelWarn, "repl: the writer's meta of a site cannot be read; this node keeps its own and tries again", "unit", u.Name)
}

// tightenPhase is a site record's fast work: the tighten, then, when the
// local meta and the writer's are both container mode, the container meta
// phase.
//
// The tighten (7.): under the site's meta mutex, N = the writer's state now.
// Unknown changes nothing; absent removes the local meta; known writes
// Strictest(L, n) when that is tighter, and removes the trust marker when
// the writer's site is untrusted. The generation moves either way.
func (f *Follower) tightenPhase(ctx context.Context, u units.Unit) outcome {
	if f.holding() {
		return outcome{err: errHold}
	}
	id := u.Key
	ss := f.siteState(id)
	root, err := os.OpenRoot(f.dir)
	if err != nil {
		return outcome{err: err}
	}
	defer root.Close()

	busy, looked, missing := false, false, false
	container, err := func() (bool, error) {
		// The fast lane never waits on one site. A site whose mutex is
		// held (a commit of it runs) is tried again shortly.
		if !ss.mu.TryLock() {
			busy = true
			return false, nil
		}
		defer ss.mu.Unlock()
		defer func() { ss.gen++ }()
		na, err := f.fastSite(ctx, id)
		l := f.readLocal(root, id)
		looked, missing = true, l.kind != metaKnown // the writer named it, also when it does not answer now
		if err != nil {
			return false, err
		}
		nk, n := classify(&na, id)
		missing = missing && nk != metaAbsent
		p := store.Plan{Unit: u.Name, Site: id}
		switch nk {
		case metaUnknown:
			f.unknownMeta(u)
			return false, nil
		case metaAbsent:
			if l.kind == metaAbsent {
				return false, nil
			}
			p.Strict = &store.MetaWrite{Absent: true}
			p.Untrust = l.marker
		case metaKnown:
			if l.kind == metaKnown {
				if s, tighter := store.Strictest(l.meta, n); tighter {
					if p.Strict, err = f.metaWrite(s, l.mode); err != nil {
						return false, err
					}
				}
			}
			p.Untrust = !na.Trusted && l.marker
		}
		if p.Strict != nil || p.Untrust {
			if err := f.commit(root, u, p, nil); err != nil {
				return false, err
			}
		}
		return nk == metaKnown && n.Mode == store.ModeContainer && l.kind == metaKnown && l.meta.Mode == store.ModeContainer, nil
	}()
	if err != nil || busy || !container {
		return outcome{err: err, busy: busy, looked: looked, missing: missing}
	}
	return f.metaPhase(ctx, root, u) // only of a site that is here
}

// metaPhase writes a container site's meta at once, before any of its files
// (which hold its database and passwords and are never served): the final
// meta of the site rules, exact when the two reads are the same and nothing
// committed between (judged on the metas alone). It reads only the
// site route, never the unit's manifest: M and N are two site reads,
// and the trust marker comes with them, so files the follower cannot list
// never hold up the meta.
func (f *Follower) metaPhase(ctx context.Context, root *os.Root, u units.Unit) outcome {
	id := u.Key
	ss := f.siteState(id)
	// Like the tighten, the meta phase runs in the fast lane: it never waits
	// on a busy site.
	if !ss.mu.TryLock() {
		return outcome{busy: true}
	}
	g0 := ss.gen
	ss.mu.Unlock()
	ma, err := f.fastSite(ctx, id)
	if err != nil {
		return outcome{err: err}
	}
	mk, m := classify(&ma, id)
	if mk == metaUnknown {
		f.unknownMeta(u)
		return outcome{err: errUnknownMeta}
	}
	if !ss.mu.TryLock() {
		return outcome{busy: true}
	}
	defer ss.mu.Unlock()
	na, err := f.fastSite(ctx, id)
	if err != nil {
		return outcome{err: err}
	}
	nk, n := classify(&na, id)
	if nk == metaUnknown {
		f.unknownMeta(u)
		return outcome{err: errUnknownMeta}
	}
	l := f.readLocal(root, id)
	g1 := ss.gen
	if mk != metaKnown || nk != metaKnown || l.kind != metaKnown ||
		m.Mode != store.ModeContainer || n.Mode != store.ModeContainer || l.meta.Mode != store.ModeContainer {
		return outcome{} // no longer a container site on every side: the site lane applies it in full
	}
	p := store.Plan{Unit: u.Name, Site: id, Untrust: !ma.Trusted || !na.Trusted}
	s1, _ := store.Strictest(l.meta, m)
	s, _ := store.Strictest(s1, n)
	if !reflect.DeepEqual(s, l.meta) {
		if p.Strict, err = f.metaWrite(s, l.mode); err != nil {
			return outcome{err: err}
		}
	}
	exact := sameSite(&ma, &na) && g1 == g0
	if exact && ma.Trusted {
		p.Trust = siteMarker(id, &ma)
	}
	if exact {
		p.Final = &store.MetaWrite{Bytes: ma.Meta, Mtime: ma.Mtime, Mode: ma.Mode}
	} else {
		p.Trust = nil
		if p.Final, err = f.metaWrite(s, na.Mode); err != nil {
			return outcome{err: err}
		}
	}
	err = f.commit(root, u, p, nil)
	ss.gen++
	if err != nil {
		return outcome{err: err}
	}
	return outcome{metaExact: exact, dirty: !exact}
}
