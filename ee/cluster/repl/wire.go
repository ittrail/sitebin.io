//go:build ee

package repl

import (
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/internal/store"
)

// The replication routes, behind the cluster's peer gate.
const (
	JournalPath  = "/cluster/v1/journal"
	DigestsPath  = "/cluster/v1/units/digests"
	ManifestPath = "/cluster/v1/units/manifest"
	SitePath     = "/cluster/v1/units/site"
	FilePath     = "/cluster/v1/units/file"
	DeltaPath    = "/cluster/v1/units/delta"
)

// The headers of a file or delta answer, from the opened file's own stat,
// and its trailers, sent only once the whole body went out.
const (
	HeaderSize  = "Sitebin-Size"  // bytes, decimal
	HeaderMtime = "Sitebin-Mtime" // unix ns, decimal
	HeaderMode  = "Sitebin-Mode"  // permission bits, decimal

	TrailerSHA     = "Sitebin-Sha256"  // hex SHA-256 of the file's bytes as read
	TrailerChanged = "Sitebin-Changed" // "true" when the file changed while it was read
)

// Bounds.
const (
	MaxWait           = 25 * time.Second  // longest long poll
	MaxRecords        = 10000             // records per journal answer
	MaxDigests        = 5000              // units per digests page
	MaxDeltaRequest   = 4 << 20           // a delta request body
	DefaultMaxStreams = 16                // concurrent manifest, file and delta answers
	MaxManifest       = store.MaxManifest // a manifest answer
)

// The error codes of the replication routes, in wire.WriteError's shape. A
// refusal never names the unit, the path or the query.
const (
	CodeBadRequest    = "BAD_REQUEST"    // 400
	CodeBadUnit       = "BAD_UNIT"       // 400
	CodeAhead         = "AHEAD"          // 409: a digests min this journal never reaches (past its head, or another epoch)
	CodeGone          = "GONE"           // 404: the file is not (or no longer) a regular file of the unit
	CodeReconcile     = "RECONCILE"      // 410: the position is outside this journal
	CodeWalkFailed    = "WALK_FAILED"    // 500: the unit or the data folder could not be read
	CodeJournalFailed = "JOURNAL_FAILED" // 500: the journal could not be read
	CodeNotReady      = "NOT_READY"      // 503: the stores are not attached yet
	CodeSiteNotReady  = "SITE_NOT_READY" // 503: the site is held back until it is ready to be copied (Writer.SetSiteReady)
	CodeBusy          = "BUSY"           // 503, Retry-After 1
	CodeStalled       = "STALLED"        // 503: the journal cannot make marks durable
	CodeClosed        = "CLOSED"         // 503: the journal is closed
)

// JournalAnswer is the journal route's answer.
//
// The follower's cursor is Next: the seq of the last record answered, or the
// asked seq when there are none. It is never Head, which may run ahead of the
// records (an answer holds at most MaxRecords, and more may have become
// durable meanwhile): a cursor set to Head would skip what lies between.
//
// A 410 RECONCILE carries the same fields beside "error" and "message", with
// no records and Next 0, so a follower knows the head to go on from once it
// has reconciled.
type JournalAnswer struct {
	Protocol      int              `json:"protocol"`
	Epoch         uint64           `json:"epoch"`
	Boot          string           `json:"boot"`
	Head          uint64           `json:"head"`
	Next          uint64           `json:"next"`
	ServingFormat int              `json:"serving_format"`
	Records       []journal.Record `json:"records"`
}

// NotReadyDigest stands for the digest of a site that is not ready to be
// copied (Writer.SetSiteReady). It is no digest, so no follower's equals it:
// each asks for the site, and is told so.
const NotReadyDigest = "not-ready"

// UnitDigest is one unit's digest (store.Manifest.Digest), or NotReadyDigest.
type UnitDigest struct {
	Unit   string `json:"u"`
	Digest string `json:"d"`
}

// DigestsAnswer is one page of the digests, sorted by unit name. Failed names
// the units of the page's range whose listing failed on the writer: they are
// UNKNOWN, never absent. Next is the cursor of the next page, "" on the
// last one.
//
// Head is the journal position, "E.S", read before the walk the page
// comes from began: a change is marked only once it is on disk, so the walk
// shows every change up to Head. A request's min=E.S makes the writer walk
// afresh when its cached walk began before it.
type DigestsAnswer struct {
	Units  []UnitDigest `json:"units"`
	Failed []string     `json:"failed,omitempty"`
	Next   string       `json:"next,omitempty"`
	Head   string       `json:"head"`
}

// SiteAnswer is a site's meta.json and trust marker, read under its lock.
// The marker's time and mode let a container's meta phase create it from
// this answer alone, without the unit's manifest.
type SiteAnswer struct {
	Exists     bool   `json:"exists"`         // meta.json exists (Lstat: a regular file)
	Meta       []byte `json:"meta,omitempty"` // meta.json's bytes as stored
	Mtime      int64  `json:"mtime,omitempty"`
	Mode       uint32 `json:"mode,omitempty"`
	Trusted    bool   `json:"trusted"`
	TrustMtime int64  `json:"trust_mtime,omitempty"` // the marker's, when Trusted
	TrustMode  uint32 `json:"trust_mode,omitempty"`
}

// ManifestAnswer is a unit's manifest; for a site/<id> unit with the site's
// state, read in the same lock hold.
type ManifestAnswer struct {
	store.Manifest
	Site *SiteAnswer `json:"site,omitempty"` // site/<id>: read in the same lock hold
}

// DeltaRequest asks for a file as a delta against the follower's copy, whose
// signature (delta.Signature.MarshalBinary) it carries.
type DeltaRequest struct {
	Unit      string        `json:"unit"`
	Path      store.RawPath `json:"path"` // its exact bytes, valid UTF-8 or not
	Signature []byte        `json:"signature"`
}

// InboxUnit is one change the CLI made.
type InboxUnit struct {
	Unit string `json:"u"`
	Fast bool   `json:"fast"`
}

// Inbox is one CLI change note under units.InboxDir.
type Inbox struct {
	Units []InboxUnit `json:"units"`
}
