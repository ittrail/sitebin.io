//go:build ee

package featured

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/ee/ownership"
	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/provenance"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

// Options tune Build.
type Options struct {
	Observe   func(unit string, fast bool) // set on every store before the first write: the core store, accounts, ownership, salts
	NoCluster bool                         // the folder already holds a cluster (cluster.Init ran); write no cluster files
}

// Root is a data folder Build made, with the stores that wrote it.
type Root struct {
	Dir      string
	Store    *store.Store
	Accounts *account.Store
	Owner    *ownership.Store
	Sites    map[string]*store.Site // by role: plain, viewer, spa, trusted, private, locked, expired, domains, container, git
}

// fixed is the mtime of everything whose time carries meaning.
var fixed = time.Unix(1700000000, 0)

// caddyKeys are the storage keys Build writes below caddy/, in the shapes
// Caddy gives them: a certificate with its key and meta, a wildcard's key,
// the ACME account, a challenge token, an OCSP staple, the cleaning note,
// and the local CA.
var caddyKeys = []string{
	"certificates/acme-v02.api.letsencrypt.org-directory/example.test/example.test.crt",
	"certificates/acme-v02.api.letsencrypt.org-directory/example.test/example.test.key",
	"certificates/acme-v02.api.letsencrypt.org-directory/example.test/example.test.json",
	"certificates/acme-v02.api.letsencrypt.org-directory/wildcard_.example.test/wildcard_.example.test.key",
	"acme/acme-v02.api.letsencrypt.org-directory/users/ops@sitebin.example/ops.json",
	"acme/acme-v02.api.letsencrypt.org-directory/users/ops@sitebin.example/ops.key",
	"acme/acme-v02.api.letsencrypt.org-directory/challenge_tokens/example.test.json",
	"ocsp/example.test-abc123",
	"last_clean.json",
	"pki/authorities/local/root.crt",
	"pki/authorities/local/root.key",
}

// zoneVerifier trusts every domain and proves the zones it was told to.
type zoneVerifier struct {
	store.TrustingVerifier
	mu sync.Mutex
	ok map[string]bool
}

func (v *zoneVerifier) VerifyZone(_ context.Context, zone, _ string) (bool, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.ok[zone], nil
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// noise is n reproducible random bytes.
func noise(seed byte, n int) []byte {
	var s [32]byte
	s[0] = seed
	b := make([]byte, n)
	rand.NewChaCha8(s).Read(b)
	return b
}

// put writes a file below dir at the fixed time, making its folders.
func put(t testing.TB, dir, rel string, data []byte, mode os.FileMode) {
	t.Helper()
	p := filepath.Join(dir, filepath.FromSlash(rel))
	must(t, os.MkdirAll(filepath.Dir(p), 0o755))
	must(t, os.WriteFile(p, data, mode))
	must(t, os.Chtimes(p, fixed, fixed))
}

// Build writes a writer data folder holding every kind of data Sitebin
// writes, through the stores where they have a writer and directly where the
// writer is a process Build does not run (Git, containers, the licence
// manager, the cluster's own files).
func Build(t testing.TB, dir string, o Options) *Root {
	t.Helper()
	obs := o.Observe
	st, err := store.New(dir, "sitebin.example", 64<<20, 1000)
	must(t, err)
	if obs != nil {
		st.OnUnitChanged(obs)
	}
	salts := analytics.NewSalts(dir)
	if obs != nil {
		salts.OnChange(func() { obs(store.UnitSalts, true) })
	}
	acc, err := account.New(dir)
	must(t, err)
	own, err := ownership.New(dir)
	must(t, err)
	if obs != nil {
		acc.OnChange(obs)
		own.OnChange(obs)
	}
	st.SetDomainVerifier(store.TrustingVerifier{}, "sitebin.example")
	r := &Root{Dir: dir, Store: st, Accounts: acc, Owner: own, Sites: map[string]*store.Site{}}

	site := func(role string) *store.Site {
		s, _, err := st.Create()
		must(t, err)
		r.Sites[role] = s
		return s
	}
	save := func(s *store.Site, rel string, data []byte) {
		t.Helper()
		must(t, st.SaveFile(s, rel, bytes.NewReader(data)))
		must(t, os.Chtimes(filepath.Join(s.FilesDir(), filepath.FromSlash(rel)), fixed, fixed))
	}
	update := func(s *store.Site, fn func(*store.Meta)) {
		t.Helper()
		must(t, st.Update(s, func(m *store.Meta) error { fn(m); return nil }))
	}

	// Accounts first: sites, zones and ownership refer to them.
	alice, err := acc.CreateLocal("alice@example.test", "hash-not-real", "free")
	must(t, err)
	bob, err := acc.CreateOAuth(account.OIDCProv, "sub-bob", "bob@example.test", true, "free")
	must(t, err)

	// plain: nested files, a user's own .tmp, a big page, and the records a
	// site collects (stats, provenance, analytics).
	plain := site("plain")
	save(plain, "index.html", noise(1, 2<<20))
	save(plain, "a/b/c.txt", []byte("nested"))
	save(plain, "notes.tmp", []byte("a user's note"))
	save(plain, "foo.sbtmp", []byte("a user's file named like a temp"))
	save(plain, "d/x.tmp-1", []byte("another"))
	must(t, os.MkdirAll(filepath.Join(plain.FilesDir(), "empty"), 0o755))
	st.RecordView(plain)
	must(t, st.RecordProvenance(plain, provenance.Entry{Time: fixed, Action: "upload", Surface: "api"}))
	put(t, plain.Dir(), "analytics/events/2026-11-09.jsonl", []byte("{\"t\":1}\n"), 0o644)
	put(t, plain.Dir(), "analytics/events/2026-11-09.sum.json", []byte("{}\n"), 0o644)
	put(t, plain.Dir(), "analytics/imported.json", []byte("[]\n"), 0o644)
	update(plain, func(m *store.Meta) { m.OwnerAccountID = alice.ID })
	// A release: the account's storage cap through its own writer, a cache
	// policy with per-path rules, and files published as one atomic upload.
	must(t, st.SetQuotaAccountBytes(plain, 1<<30))
	update(plain, func(m *store.Meta) {
		m.Cache = store.CacheHour
		m.CacheRules = []store.CacheRule{{Pattern: "*.dmg", Cache: store.CacheImmutable}, {Pattern: "stable/*.yml", Cache: store.CacheRevalidate}}
	})
	release, err := st.BeginMerge(plain)
	must(t, err)
	must(t, release.SaveFile("stable/app.dmg", bytes.NewReader(noise(6, 4096))))
	must(t, release.SaveFile("stable/latest.yml", strings.NewReader("version: 1.2.3\n")))
	must(t, release.Commit())
	for _, rel := range []string{"stable/app.dmg", "stable/latest.yml"} {
		must(t, os.Chtimes(filepath.Join(plain.FilesDir(), filepath.FromSlash(rel)), fixed, fixed))
	}
	// The staging folder's parent, tmp/, is node-local: Junk adds it.
	must(t, os.Remove(filepath.Join(dir, "tmp")))

	viewer := site("viewer")
	put(t, viewer.FilesDir(), "_raw/doc.pdf", noise(2, 4096), 0o644)
	put(t, viewer.FilesDir(), "index.html", []byte("<!doctype html><title>files</title>\n"), 0o644)
	update(viewer, func(m *store.Meta) { m.Mode = store.ModeViewer })

	spa := site("spa")
	save(spa, "index.html", []byte("<!doctype html><title>app</title>"))
	must(t, st.WriteSPAMarker(spa))

	trusted := site("trusted")
	save(trusted, "index.html", []byte("<!doctype html><form></form>"))
	must(t, st.SetTrusted(trusted, true))
	contact, err := st.AddForm(trusted, store.Form{Name: "contact", Recipient: "owner@example.test"}, 3)
	must(t, err)
	update(trusted, func(m *store.Meta) { m.OwnerAccountID = alice.ID })
	// A recipient the owner's account already holds: active at once,
	// confirmed through the account. And the first form's recipient stopped
	// it, then its owner asked again: pending, the stop kept.
	_, err = st.AddFormKnown(trusted, store.Form{Name: "known", Recipient: "alice@example.test"}, 3, &store.FormShortcut{Owner: alice.ID, Via: store.FormViaSignIn})
	must(t, err)
	_, _, err = st.StopForm(trusted, contact.Key, "owner@example.test")
	must(t, err)
	_, err = st.RequestConfirmationKnown(trusted, contact.Key, &store.FormShortcut{Owner: alice.ID, Via: store.FormViaAccount})
	must(t, err)
	for _, f := range trusted.Meta.Forms {
		if (f.Name == "known" && f.ConfirmedVia != store.FormViaSignIn) || (f.Name == "contact" && (f.Status != store.FormPending || f.StoppedAt == nil)) {
			t.Fatalf("featured: form %q is %+v", f.Name, f)
		}
	}
	// The known form also posts to a webhook, verified and with a secret that
	// was changed since.
	known := trusted.Meta.Forms[1]
	hook := store.NewFormWebhook("https://hooks.example.com/known")
	_, _, err = st.UpdateForm(trusted, known.Key, store.FormPatch{Webhook: hook})
	must(t, err)
	_, err = st.VerifyFormWebhook(trusted, known.Key, hook.URL, hook.CodeID)
	must(t, err)
	_, err = st.RotateFormWebhookSecret(trusted, known.Key, hook.SecretID)
	must(t, err)

	private := site("private")
	save(private, "index.html", []byte("<!doctype html><title>private</title>"))
	update(private, func(m *store.Meta) {
		m.ViewPasswordProtected = true
		m.ViewPasswordHash = auth.HashPassword("view-secret")
		m.OwnerAccountID = bob.ID
	})

	locked := site("locked")
	save(locked, "index.html", []byte("<!doctype html><title>locked</title>"))
	_, err = st.SetLock(locked, &store.SiteLock{At: fixed, By: store.LockByAdmin, Reason: "abuse case"})
	must(t, err)

	expired := site("expired")
	save(expired, "index.html", []byte("<!doctype html><title>old</title>"))
	update(expired, func(m *store.Meta) { past := fixed; m.ExpiresAt = &past })

	domains := site("domains")
	save(domains, "index.html", []byte("<!doctype html><title>domains</title>"))
	// names a user chose that look like temp files: they must replicate
	for _, d := range []string{"example.test", "example.test/docs", "www.example.test", "www.tmp-shop.example", "api.tmp1.example", "tmp-paths.example/v.tmp-2", "tmp-paths.example/notes.tmp"} {
		must(t, st.AddDomain(domains, d))
	}
	must(t, st.SetDomainRedirect(domains, "www.example.test", "example.test", 301))
	must(t, st.SetViewAddress(domains, store.ViewOff, "", 0))

	// container: a compose file, a database the app wrote, a link inside the
	// tree, and generated addresses.
	container := site("container")
	save(container, store.ComposeFile, []byte("services:\n  web:\n    image: alpine-node-22\n    http: [8080]\n  admin:\n    image: alpine-node-22\n    http: [9090]\n"))
	put(t, container.FilesDir(), "db/ibdata1", noise(3, 4<<20), 0o600)
	if err := os.Symlink("db", filepath.Join(container.FilesDir(), "current")); err != nil {
		t.Logf("featured: no symlinks here, the container site has no link: %v", err)
	}
	update(container, func(m *store.Meta) {
		m.Mode = store.ModeContainer
		m.Container = &store.ContainerMeta{Enabled: true, Status: store.ContainerRunning,
			Restoring: map[string]time.Time{"db": time.Date(2026, 12, 1, 2, 3, 4, 500, time.UTC)}}
	})
	must(t, st.SyncAddresses(container, []string{"web:8080", "admin:9090"}))

	// git: what a push leaves, bare repository files and the gc markers.
	git := site("git")
	save(git, "index.html", []byte("<!doctype html><title>git</title>"))
	put(t, git.Dir(), "git/HEAD", []byte("ref: refs/heads/main\n"), 0o644)
	put(t, git.Dir(), "git/refs/heads/main", []byte(strings.Repeat("a", 40)+"\n"), 0o644)
	put(t, git.Dir(), "git/objects/pack/pack-1.pack", noise(4, 2<<20), 0o444)
	put(t, git.Dir(), "git/sitebin-gc", nil, 0o644)
	put(t, git.Dir(), "git/refs/heads/tmp_fix", []byte(strings.Repeat("b", 40)+"\n"), 0o644)
	put(t, git.Dir(), "git/refs/heads/tmp_team/feature", []byte(strings.Repeat("c", 40)+"\n"), 0o644)

	// Salts, for today and yesterday.
	now := time.Now().UTC()
	for _, d := range []string{now.Format("2006-01-02"), now.AddDate(0, 0, -1).Format("2006-01-02")} {
		_, err := salts.For(d)
		must(t, err)
	}

	// Account data: markers at a fixed old mtime, a token, tags, a billing
	// link, a log; and the indexes the creates claimed.
	for _, link := range []struct {
		a *account.Account
		s *store.Site
	}{{alice, plain}, {alice, trusted}, {bob, private}} {
		must(t, acc.LinkSite(link.a, link.s.ViewID))
		m := filepath.Join(dir, "accounts", link.a.ID, "sites", link.s.ViewID)
		must(t, os.Chtimes(m, fixed, fixed))
	}
	_, _, err = acc.CreateToken(alice, "ci")
	must(t, err)
	must(t, acc.UpdateTags(alice.ID, func(r *account.TagRegistry) error {
		r.Sites = map[string][]string{plain.ViewID: {"blue"}}
		return nil
	}))
	must(t, acc.LinkBilling(alice, "stripe", "cus_featured"))
	must(t, acc.RecordProvenance(alice.ID, provenance.Entry{Time: fixed, Action: "login", Surface: "web"}))

	// Zones: one verified, one pending.
	st.SetZoneCheck(func(string) (int, error) { return 3, nil })
	zv := &zoneVerifier{ok: map[string]bool{}}
	st.SetDomainVerifier(zv, "sitebin.example")
	ctx := context.Background()
	if _, err := st.ClaimZone(ctx, alice.ID, "verified.example"); !errors.Is(err, store.ErrZonePending) {
		t.Fatalf("first claim of a zone: %v", err)
	}
	zv.ok["verified.example"] = true
	if _, err := st.ClaimZone(ctx, alice.ID, "verified.example"); err != nil {
		t.Fatalf("second claim of a zone: %v", err)
	}
	if _, err := st.ClaimZone(ctx, bob.ID, "pending.example"); !errors.Is(err, store.ErrZonePending) {
		t.Fatalf("claim of an unproven zone: %v", err)
	}
	// zones a user named like temp files, one verified, one pending
	st.ClaimZone(ctx, alice.ID, "shop.tmp-x.de")
	zv.ok["shop.tmp-x.de"] = true
	if _, err := st.ClaimZone(ctx, alice.ID, "shop.tmp-x.de"); err != nil {
		t.Fatalf("claim of shop.tmp-x.de: %v", err)
	}
	if _, err := st.ClaimZone(ctx, bob.ID, "shop.tmp-y.de"); !errors.Is(err, store.ErrZonePending) {
		t.Fatalf("claim of shop.tmp-y.de: %v", err)
	}

	must(t, st.AddReport(store.Report{Time: fixed, Target: "https://x.example/", Reason: "phishing", Via: store.ReportViaPage}))

	// Ownership: an offer, an invitation and a share marker.
	_, err = own.CreateOffer(ownership.Offer{Sites: []string{plain.ViewID}, From: alice.ID, ToEmail: "bob@example.test", AcceptBy: fixed.Add(72 * time.Hour), Created: fixed}, 100)
	must(t, err)
	_, err = own.CreateInvite(ownership.Invite{Site: trusted.ViewID, From: alice.ID, ToEmail: "bob@example.test", Created: fixed}, 100)
	must(t, err)
	must(t, own.LinkShare(bob.ID, trusted.ViewID))
	must(t, os.Chtimes(filepath.Join(dir, "ownership", "shares", bob.ID, trusted.ViewID), fixed, fixed))

	// The instance's own files.
	put(t, dir, ".secret", noise(5, 32), 0o600)
	put(t, dir, store.AbuseRulesFile, []byte("{}\n"), 0o644)
	must(t, store.WriteBackupMark(dir, store.BackupMark{At: fixed, Entries: 12, Bytes: 1234}))
	sum := sha256.Sum256([]byte("stripe:evt_featured"))
	put(t, dir, "billing-events/"+hex.EncodeToString(sum[:]), nil, 0o644)
	put(t, dir, "license/license.key", []byte("a.b.c.d\n"), 0o600)
	put(t, dir, "license/bound-elsewhere", []byte("x\n"), 0o600)
	put(t, dir, "license/trial-start", []byte(fixed.Format(time.RFC3339)), 0o600)
	put(t, dir, "containers/limits.json", []byte("{\"cpus\":0.5}\n"), 0o644)

	// Caddy's storage, as its file system keeps it: every key a unit of its
	// own (caddy/<key>), at the fixed time and Caddy's modes: 0600 files in
	// 0700 folders (caddy/ itself is Sitebin's, 0755), which a follower must
	// make the same. The contents are noise standing in for
	// certificates and private keys.
	must(t, os.MkdirAll(filepath.Join(dir, "caddy"), 0o755))
	for i, key := range caddyKeys {
		must(t, os.MkdirAll(filepath.Dir(filepath.Join(dir, "caddy", filepath.FromSlash(key))), 0o700))
		put(t, dir, units.CaddyName(key), noise(byte(10+i), 600), 0o600)
	}

	if !o.NoCluster {
		id := ids.New()
		ca, err := pki.NewCA(id, fixed)
		must(t, err)
		key, err := pki.EncodeKey(ca.Key)
		must(t, err)
		put(t, dir, "cluster/ca/ca.crt", pki.EncodeCert(ca.Cert), 0o644)
		put(t, dir, "cluster/ca/ca.key", key, 0o600)
		put(t, dir, "cluster/id", []byte(id+"\n"), 0o600)
	}
	return r
}

// Junk adds one of every temporary and node-local entry, and one stray.
func (r *Root) Junk(t testing.TB) {
	t.Helper()
	plain, git := r.Sites["plain"], r.Sites["git"]
	acct, err := r.Accounts.ListIDs()
	must(t, err)
	if len(acct) == 0 {
		t.Fatal("featured: no account for the junk")
	}
	sp, gp := "sites/"+plain.ViewID+"/", "sites/"+git.ViewID+"/"
	for _, rel := range []string{
		// Sitebin's own scratch files
		sp + "files/x.sbtmp-0123abcd", sp + "files/d/y.sbtmp-ab12cd34",
		sp + ".replace-commit-1/files/a",
		sp + "meta.json.tmp", sp + "stats.json.tmp",
		sp + "analytics/events/2026-11-09.jsonl.tmp123", sp + "analytics/events/2026-11-09.over.tmp7", sp + "analytics/imported.json.tmp9",
		gp + "git/HEAD.lock", gp + "git/refs/heads/main.lock", gp + "git/objects/pack/tmp_pack_x", gp + "git/objects/pack/.tmp-1",
		gp + "git/objects/incoming-x/00/y", gp + "git/objects/tmp_objdir-x/z",
		"analytics/salts/.tmp-1", "zones/x.example.json.tmp", "zones/pending/y.example~" + acct[0] + ".json.tmp",
		"accounts/" + acct[0] + "/account.json.tmp", "accounts/" + acct[0] + "/tags.json.tmp-1",
		"ownership/offers/o.json.tmp-1", "license/license.key.tmp", "containers/.limits-1", ".backup-last-1.tmp",
		"cluster/id-1.tmp", "cluster/ca/ca.key.tmp-1",
		path.Join(path.Dir(units.CaddyName(caddyKeys[0])), units.CaddyTempPrefix+"0123456789abcdef"),
		// node-local
		"cluster/node/node.json", "cluster/node/staging/abc/plan.json", units.JournalDir + "/00000001.seg", units.AppliedFile,
		"cluster/lock", "cluster/inbox/x.json", "caddy/Caddyfile", "caddy/locks/x.lock", "caddy-home/x",
		"gitstate/empty.gitconfig", "db-dumps/" + plain.ViewID + "/db.mysql.sql", "db-restore/" + plain.ViewID + "/db.mysql.sql", "tmp/x", "tmp/replace-" + plain.ViewID + "-1/f",
		// a stray no rule names
		"lost+found/x",
	} {
		put(t, r.Dir, rel, []byte("junk"), 0o644)
	}
	// the cluster's own state file, unless a real one is there
	if _, err := os.Lstat(filepath.Join(r.Dir, "cluster", "cluster.json")); errors.Is(err, os.ErrNotExist) {
		put(t, r.Dir, "cluster/cluster.json", []byte("{}\n"), 0o600)
	}
}

// SnapshotOptions are the options to compare two data folders by what a
// cluster replicates: node-local and temporary paths are left out, and an
// index link compares by the site it names, not by how the platform spells
// the path.
func SnapshotOptions() storetest.Options {
	return storetest.Options{
		Skip: units.Skip,
		Link: func(rel, target string) string {
			if store.IsIndexPath(rel) {
				return "site:" + path.Base(strings.ReplaceAll(strings.TrimRight(target, `/\`), `\`, "/"))
			}
			return target
		},
	}
}
