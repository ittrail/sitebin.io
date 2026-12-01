package store

// The names of the units of replicable state. A unit is the smallest piece of
// the data tree that a cluster replicates as one: the store names the unit
// each change touches (changes.go), and the cluster layer ships it. The names
// are part of the replication protocol; do not change them.
const (
	// UnitZones is the account zones folder (zones/, zones/pending/).
	UnitZones = "zones"
	// UnitReports is the abuse reports folder.
	UnitReports = "reports"
	// UnitSalts is the analytics salts.
	UnitSalts = "salts"
	// UnitSecret is the instance's .secret. It never changes after the first
	// start, so nothing marks it: replication finds it by reconciliation.
	UnitSecret = "secret"
	// UnitAbuseRules is the operator's hand-edited abuse-rules.json. Only the
	// writer's scanner reads it; reconciliation alone carries it.
	UnitAbuseRules = "abuse-rules"
	// UnitBackupMark is the last-backup marker. Only `sitebin backup` writes
	// it, and marks it through the CLI inbox.
	UnitBackupMark = "backup-mark"
)

// SiteUnit is the unit of one site's folder, except its stats unit and its Git
// repository: meta.json and files/.
func SiteUnit(viewID string) string { return "site/" + viewID }

// SiteStatsUnit is the unit of a site's stats.json, its provenance.jsonl and
// its analytics/ data (the fast-moving records).
func SiteStatsUnit(viewID string) string { return "site/" + viewID + "/stats" }

// SiteGitUnit is the unit of a site's bare Git repository.
func SiteGitUnit(viewID string) string { return "site/" + viewID + "/git" }

// IndexUnit is the unit of one index link; rel is the link's slash path
// below the data dir ("edit-index/<id>", "path-index/<host>/<enc>").
func IndexUnit(rel string) string { return "index/" + rel }
