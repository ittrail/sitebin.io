//go:build ee

package units_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/internal/featured"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/internal/storetest"
)

type diskPath struct {
	rel string
	dir bool
}

// disk lists every path below dir without following links.
func disk(t *testing.T, dir string) []diskPath {
	t.Helper()
	var out []diskPath
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		if rel == "." {
			return nil
		}
		out = append(out, diskPath{filepath.ToSlash(rel), d.IsDir()})
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func openRoot(t *testing.T, dir string) *os.Root {
	t.Helper()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r
}

func quiet() *slog.Logger { return slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)) }

func isStray(rel string) bool { return rel == "lost+found" || strings.HasPrefix(rel, "lost+found/") }

func TestEveryPathIsClassified(t *testing.T) {
	dir := t.TempDir()
	r := featured.Build(t, dir, featured.Options{})
	built := map[string]bool{}
	for _, p := range disk(t, dir) {
		built[p.rel] = true
		_, class, err := units.Of(p.rel, p.dir)
		if err != nil {
			t.Errorf("built path %s: %v", p.rel, err)
			continue
		}
		switch {
		case class == units.InUnit, class == units.Structural && p.dir:
		default:
			t.Errorf("built path %s (dir %v) is class %d: a user file must be in a unit", p.rel, p.dir, class)
		}
	}
	r.Junk(t)
	junk := 0
	for _, p := range disk(t, dir) {
		if built[p.rel] {
			continue
		}
		junk++
		_, class, err := units.Of(p.rel, p.dir)
		if isStray(p.rel) {
			if !errors.Is(err, units.ErrUnclassified) {
				t.Errorf("stray %s: err = %v", p.rel, err)
			}
			continue
		}
		if err != nil {
			t.Errorf("junk path %s: %v", p.rel, err)
			continue
		}
		if class != units.Temp && class != units.NodeLocalClass {
			t.Errorf("junk path %s is class %d, want Temp or NodeLocal", p.rel, class)
		}
	}
	if junk < 15 {
		t.Errorf("Junk added only %d paths", junk)
	}
}

func TestUnclassifiedPathFails(t *testing.T) {
	id := ids.NewViewID()
	for _, rel := range []string{"sites/" + id + "/surprise", "newthing/x", "accounts-x/y", "sites/NOTANID", "analytics/other", "containers/other.json", "cluster/other", "account-index/nope/k", "edit-index/a/b"} {
		_, _, err := units.Of(rel, false)
		if !errors.Is(err, units.ErrUnclassified) {
			t.Errorf("Of(%q) = %v, want ErrUnclassified", rel, err)
			continue
		}
		if !strings.Contains(err.Error(), rel) {
			t.Errorf("Of(%q): message %q does not name the path", rel, err)
		}
	}
}

// A backslash is an ordinary name byte on unix, where the writer's file
// system holds it like any other; on Windows, which takes it for a
// separator, a path with one is no path of any unit.
func TestBackslashIsANameByteOnUnix(t *testing.T) {
	id := ids.NewViewID()
	rel := "sites/" + id + `/files/a\b.html`
	u, class, err := units.Of(rel, false)
	if runtime.GOOS == "windows" {
		if !errors.Is(err, units.ErrUnclassified) {
			t.Fatalf("Of(%q) on Windows = %v %v %v, want ErrUnclassified", rel, u, class, err)
		}
		return
	}
	if err != nil || class != units.InUnit || u.Name != "site/"+id {
		t.Fatalf("Of(%q) = %v %v %v, want the site's unit", rel, u, class, err)
	}
}

// entriesOf is what the unit name lists at now, as Walk lists it.
func entriesOf(t *testing.T, root *os.Root, name string, now time.Time) []store.Entry {
	t.Helper()
	u, err := units.Parse(name)
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.WalkUnit(root, name, u.Roots(), units.SkipAt(now))
	if err != nil {
		t.Fatal(err)
	}
	return m.Entries
}

func TestWalkSkipsUnclassified(t *testing.T) {
	dir := t.TempDir()
	r := featured.Build(t, dir, featured.Options{})
	r.Junk(t)
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	root := openRoot(t, dir)
	var first units.WalkResult
	for i := 0; i < 2; i++ {
		res, err := units.Walk(root, time.Now(), log)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(res.Unclassified, []string{"lost+found"}) {
			t.Fatalf("Unclassified = %v", res.Unclassified)
		}
		if i == 0 {
			first = res
		}
	}
	if n := strings.Count(buf.String(), "lost+found"); n != 1 {
		t.Errorf("lost+found logged %d times over two walks:\n%s", n, buf.String())
	}
	for name := range first.Units {
		for _, e := range entriesOf(t, root, name, time.Now()) {
			if isStray(e.Path) {
				t.Errorf("unit %s lists %s", name, e.Path)
			}
		}
	}
	if len(first.Units) < 30 {
		t.Errorf("only %d units found", len(first.Units))
	}
}

func TestDigestsIgnoreStrayPaths(t *testing.T) {
	dir := t.TempDir()
	r := featured.Build(t, dir, featured.Options{})
	root := openRoot(t, dir)
	now := time.Now()
	before, err := units.Walk(root, now, quiet())
	if err != nil {
		t.Fatal(err)
	}
	r.Junk(t)
	after, err := units.Walk(root, now, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if len(before.Units) != len(after.Units) {
		t.Fatalf("units %d != %d", len(before.Units), len(after.Units))
	}
	for name, m := range before.Units {
		if got := after.Units[name].Digest(); got != m.Digest() {
			t.Errorf("unit %s: digest changed by junk and strays", name)
		}
	}
}

func TestParseRoundTrip(t *testing.T) {
	id := ids.NewViewID()
	names := map[string]units.Kind{
		"site/" + id:                  units.Site,
		"site/" + id + "/stats":       units.SiteStats,
		"site/" + id + "/git":         units.SiteGit,
		"index/edit-index/" + id:      units.Index,
		"index/path-index/h.test/a+b": units.Index,
		"zones":                       units.Zones,
		"reports":                     units.Reports,
		"salts":                       units.Salts,
		"secret":                      units.Secret,
		"abuse-rules":                 units.AbuseRules,
		"backup-mark":                 units.BackupMark,
		"cluster-ca":                  units.ClusterCA,
		"cluster-id":                  units.ClusterID,
		"account/" + id:               units.Account,
		"account-index/email/ab12":    units.AccountIndex,
		"ownership":                   units.Ownership,
		"billing-events":              units.BillingEvents,
		"license":                     units.License,
		"container-limits":            units.ContainerLimits,
		"caddy/last_clean.json":       units.CaddyKey,
		units.CaddyName("certificates/acme-v02.api.letsencrypt.org-directory/example.test/example.test.crt"): units.CaddyKey,
	}
	for name, kind := range names {
		u, err := units.Parse(name)
		if err != nil {
			t.Errorf("Parse(%q): %v", name, err)
			continue
		}
		if u.Name != name || u.Kind != kind {
			t.Errorf("Parse(%q) = %+v, want kind %s", name, u, kind)
		}
		roots := u.Roots()
		if len(roots) == 0 {
			t.Errorf("%s: no roots", name)
			continue
		}
		for _, r := range roots {
			if !u.Contains(r) || !u.Contains(r+"/child") {
				t.Errorf("%s: does not contain its root %s", name, r)
			}
			if u.Contains(r+"x") || u.Contains(r+"x/child") || u.Contains("elsewhere/"+r) {
				t.Errorf("%s: contains a sibling of %s", name, r)
			}
		}
	}
	// the AccountName helpers build parseable names
	if u, err := units.Parse(units.AccountName(id)); err != nil || u.Kind != units.Account || u.Key != id {
		t.Errorf("AccountName: %+v %v", u, err)
	}
	if u, err := units.Parse(units.AccountIndexName("oauth", "k-1")); err != nil || u.Kind != units.AccountIndex || u.Key != "oauth/k-1" {
		t.Errorf("AccountIndexName: %+v %v", u, err)
	}
	if u, err := units.Parse(units.CaddyName("ocsp/example.test-abc123")); err != nil || u.Kind != units.CaddyKey || u.Key != "ocsp/example.test-abc123" ||
		!slices.Equal(u.Roots(), []string{"caddy/ocsp/example.test-abc123"}) {
		t.Errorf("CaddyName: %+v %v", u, err)
	}
	// one site's units do not contain another's
	a, _ := units.Parse("site/" + id)
	b, _ := units.Parse("site/" + ids.NewViewID())
	if a.Contains(b.Roots()[0]) {
		t.Error("a site unit contains another site's meta")
	}
	// a site unit holds the files, not the stats
	if a.Contains("sites/"+id+"/stats.json") || !a.Contains("sites/"+id+"/files/a/b") {
		t.Error("site unit boundaries wrong")
	}
}

func TestParseRefuses(t *testing.T) {
	for _, name := range []string{
		"site/../x", "site/ABC", "index/edit-index/../edit-index/x", "account-index/nope/k",
		"account/x/y", "zones/", "", "frob", "account/", "account/..", "account-index/email/", "account-index/email/a/b",
		"site/" + ids.NewViewID() + "/other", "index/edit-index", "index/nope/x", "ownership/x", "container-limits/x", "Zones",
		"caddy", "caddy/", "caddy/Caddyfile", "caddy/locks", "caddy/locks/x.lock", "caddy/a b", "caddy/a//b", "caddy/../x",
		"caddy/" + units.CaddyTempPrefix + "0123456789abcdef", "caddy/a/" + units.CaddyTempPrefix + "0123456789abcdef",
		"caddy/" + units.CaddyTempPrefix + "0123456789abcdef/b", "Caddy/x", "caddyx/y",
	} {
		if _, err := units.Parse(name); !errors.Is(err, units.ErrBadUnit) {
			t.Errorf("Parse(%q) = %v, want ErrBadUnit", name, err)
		}
	}
}

func TestTempOnlySitebinsOwn(t *testing.T) {
	id := ids.NewViewID()
	site := "sites/" + id + "/"
	cases := []struct {
		rel  string
		temp bool
	}{
		{site + "files/notes.tmp", false},
		{site + "files/a.tmp-1", false},
		{site + "files/.limits-x", false},
		{site + "files/foo.sbtmp", false}, // a user file named like files.go's temp (written under the site lock)
		{site + "files/x.sbtmp-ab12cd34", true},
		{site + "files/x.sbtmp-ab12cd3", false},
		{site + "files/d/x.sbtmp-ab12cd34", true},
		{site + "files/x.sbtmp-ABCDEF12", false},
		{site + ".replace-commit-1", true},
		{site + ".replace-commit-1/files/a", true},
		{site + "stats.json.tmp", true},
		{site + "meta.json.tmp", true},
		{site + "analytics/events/2026-11-09.jsonl.tmp123", true},
		{site + "analytics/events/2026-11-09.over.tmp9", true},
		{site + "analytics/imported.json.tmp1", true},
		{site + "git/HEAD.lock", true},
		{site + "git/refs/heads/main.lock", true},
		{site + "git/objects/pack/tmp_pack_abc", true},
		{site + "git/objects/pack/.tmp-1", true},
		{site + "git/objects/incoming-abc", true},
		{site + "git/objects/incoming-abc/00/x", true},
		{site + "git/objects/tmp_objdir-abc/x", true},
		{site + "git/objects/pack/pack-1.pack", false},
		{site + "git/sitebin-gc", false},
		{site + "git/objects/aa/incoming-x", false},
		{"analytics/salts/.tmp-1", true},
		{"analytics/salts/2026-11-09", false},
		{"zones/x.example.json.tmp", true},
		{"accounts/" + id + "/account.json.tmp", true},
		{"accounts/" + id + "/account.json.tmp-123", true},
		{"cluster/id-1234.tmp", true},
		{"containers/.limits-123", true},
		{".backup-last-123.tmp", true},
		{"containers/limits.json", false},
		{"zones/x.example.json", false},
		// names a user chooses
		{"domain-index/www.tmp-shop.com", false},
		{"domain-index/api.tmp1.example.com", false},
		{"domain-index/x.tmp", false},
		{"path-index/www.tmp-shop.com", false},
		{"path-index/example.com/notes.tmp", false},
		{"path-index/example.com/v.tmp-2", false},
		{"edit-index/a.tmp", false},
		{"address-index/a.tmp-1", false},
		{"zones/shop.tmp-x.de.json", false},
		{"zones/pending/shop.tmp-x.de~acct.json", false},
		{"zones/pending/shop.tmp-x.de~acct.json.tmp", true},
		{site + "git/refs/heads/tmp_fix", false},
		{site + "git/refs/heads/tmp_team/feature", false},
		{site + "git/refs/heads/.tmp-x", false},
		{site + "git/refs/heads/x.lock", true},
		{"newthing.tmp", false}, // no writer of ours: unclassified, not hidden as temp
		// the certstore's temp name of a Caddy key, and only that shape
		{"caddy/.sitebin-tmp-0123456789abcdef", true},
		{"caddy/d/.sitebin-tmp-0123456789abcdef", true},
		{"caddy/.sitebin-tmp-0123456789abcdef/b", true}, // below a temp's name: no key holds it
		{"caddy/d/.sitebin-tmp-0123456789ABCDEF", false},
		{"caddy/d/.sitebin-tmp-0123456789abcde", false},
		{"caddy/d/.sitebin-tmp-0123456789abcdef0", false},
		{"caddy/x.crt.sitebin-tmp-0123456789abcdef", false}, // a key that ends in the shape is a key
		{"caddy/a.sitebin-tmp-0123456789abcdef/b", false},
		{"sites/.sitebin-tmp-0123456789abcdef", false},
	}
	for _, c := range cases {
		if got := units.IsTemp(c.rel); got != c.temp {
			t.Errorf("IsTemp(%q) = %v, want %v", c.rel, got, c.temp)
		}
	}
	// the classes agree
	if _, c, err := units.Of(site+"files/notes.tmp", false); err != nil || c != units.InUnit {
		t.Errorf("notes.tmp: %d %v", c, err)
	}
	for _, rel := range []string{site + "files/x.sbtmp-ab12cd34", site + ".replace-commit-1", site + "stats.json.tmp", "analytics/salts/.tmp-1"} {
		if _, c, err := units.Of(rel, false); err != nil || c != units.Temp {
			t.Errorf("Of(%s) = %d %v, want Temp", rel, c, err)
		}
	}
	if !units.Skip(site+"files/x.sbtmp-ab12cd34", false) || units.Skip(site+"files/notes.tmp", false) {
		t.Error("Skip disagrees with IsTemp")
	}
}

// What a former writer set aside (cluster/diverged) and a restore's marker
// (cluster/restored) are this node's own: never replicated, never a unit,
// and left out of a snapshot.
func TestDivergedIsNodeLocal(t *testing.T) {
	for _, c := range []struct {
		rel string
		dir bool
	}{
		{"cluster/diverged", true}, {"cluster/diverged/x", false},
		{"cluster/diverged/3-20261120T101500Z/units/sites/a/meta.json", false},
		{"cluster/restored", false},
	} {
		_, class, err := units.Of(c.rel, c.dir)
		if err != nil || class != units.NodeLocalClass {
			t.Errorf("Of(%q) = %d, %v, want NodeLocal", c.rel, class, err)
		}
		if !units.Skip(c.rel, c.dir) {
			t.Errorf("Skip(%q) = false", c.rel)
		}
	}
	if !slices.Contains(units.NodeLocal(), "cluster/diverged") || !slices.Contains(units.NodeLocal(), "cluster/restored") {
		t.Errorf("NodeLocal() = %v, missing cluster/diverged or cluster/restored", units.NodeLocal())
	}
	for _, rel := range []string{"cluster/divergedx", "cluster/restoredx"} {
		if _, class, _ := units.Of(rel, false); class == units.NodeLocalClass {
			t.Errorf("%q is node-local", rel)
		}
	}
}

func TestNodeLocalNeverAUnit(t *testing.T) {
	for _, rel := range []string{
		"cluster/cluster.json", "cluster/node/node.key", "cluster/node", "cluster/lock", "cluster/left",
		"cluster/inbox/x.json", "caddy/Caddyfile", "caddy/locks/x", "caddy-home/x", "gitstate/empty.gitconfig", "tmp/x", "tmp", "db-dumps/x", "db-dumps", "db-restore/x", "db-restore",
		units.JournalDir + "/00000001.seg", units.StagingDir + "/abc/plan.json", units.AppliedFile, units.InboxDir,
	} {
		_, class, err := units.Of(rel, false)
		if err != nil || class != units.NodeLocalClass {
			t.Errorf("Of(%q) = %d, %v, want NodeLocal", rel, class, err)
		}
		if !units.Skip(rel, false) {
			t.Errorf("Skip(%q) = false", rel)
		}
	}
	for _, rel := range []string{"cluster/ca/ca.crt", "cluster/id", "cluster/clusterx", "caddyx/y", "tmpx", "caddy", "caddy/certificates/x", "caddy/Caddyfilex", "caddy/locksx"} {
		if _, class, _ := units.Of(rel, rel == "caddy"); class == units.NodeLocalClass {
			t.Errorf("%q is node-local", rel)
		}
	}
	// A Caddy key is now its own unit, not the node's.
	if u, class, err := units.Of("caddy/certificates/x", false); err != nil || class != units.InUnit || u.Name != "caddy/certificates/x" || u.Kind != units.CaddyKey {
		t.Errorf("Of(caddy/certificates/x) = %+v %d %v, want the unit caddy/certificates/x", u, class, err)
	}
	if nl := units.NodeLocal(); slices.Contains(nl, "caddy") || !slices.Contains(nl, "caddy/Caddyfile") || !slices.Contains(nl, "caddy/locks") {
		t.Errorf("NodeLocal() = %v: caddy/ is no longer node-local as a whole, its Caddyfile and locks/ are", nl)
	}
	nl := units.NodeLocal()
	nl[0] = "mutated"
	if units.NodeLocal()[0] == "mutated" {
		t.Error("NodeLocal returns its own slice")
	}
}

// Caddy's storage below caddy/: every key is its own
// unit, on the fast lane and counting for serving; the folders are
// structural, the certstore's temp name is Temp, and the Caddyfile and
// locks/ stay the node's own.
func TestCaddyKeyUnits(t *testing.T) {
	const (
		issuer = "certificates/acme-v02.api.letsencrypt.org-directory"
		cert   = issuer + "/example.test/example.test.crt"
		tmp    = units.CaddyTempPrefix + "0123456789abcdef"
	)
	seg := func(c string, n int) string { return strings.Repeat(c, n) }
	k1024 := seg("a", 255) + "/" + seg("b", 255) + "/" + seg("c", 255) + "/" + seg("d", 254) + "/e"
	const bad = units.Class(-1) // unclassified
	cases := []struct {
		rel   string
		dir   bool
		class units.Class
	}{
		{"caddy", true, units.Structural},
		{"caddy/certificates", true, units.Structural},
		{"caddy/" + issuer, true, units.Structural},
		{"caddy/" + issuer + "/example.test", true, units.Structural},
		{"caddy/pki/authorities/local", true, units.Structural},
		{"caddy/a b", true, units.Structural}, // any folder; what lies in it is judged by its own name
		{"caddy/" + cert, false, units.InUnit},
		{"caddy/" + issuer + "/wildcard_.example.test/wildcard_.example.test.key", false, units.InUnit},
		{"caddy/acme/acme-v02.api.letsencrypt.org-directory/users/ops@sitebin.example/ops.json", false, units.InUnit},
		{"caddy/ocsp/example.test-abc123", false, units.InUnit},
		{"caddy/last_clean.json", false, units.InUnit},
		{"caddy/pki/authorities/local/root.crt", false, units.InUnit},
		{"caddy/certificates/x", false, units.InUnit},
		{"caddy/caddy/Caddyfile", false, units.InUnit}, // only the top Caddyfile is the node's
		{"caddy/a/locks/x.lock", false, units.InUnit},  // only the top locks/ is the node's
		{"caddy/" + k1024, false, units.InUnit},
		{"caddy/Caddyfile", false, units.NodeLocalClass},
		{"caddy/locks", true, units.NodeLocalClass},
		{"caddy/locks/issue_cert_example.test.lock", false, units.NodeLocalClass},
		{"caddy/locks/a/b", false, units.NodeLocalClass},
		// the certstore's temp: a sibling of the key, a whole segment
		{"caddy/" + issuer + "/example.test/" + tmp, false, units.Temp},
		{"caddy/" + tmp, false, units.Temp}, // a top-level key's, such as last_clean.json
		// not the temp segment: an ordinary key
		{"caddy/" + cert + ".sitebin-tmp-0123456789abcdef", false, units.InUnit},
		{"caddy/" + issuer + "/example.test/" + units.CaddyTempPrefix + "0123456789ABCDEF", false, units.InUnit},
		{"caddy/" + issuer + "/example.test/" + units.CaddyTempPrefix + "0123456789abcde", false, units.InUnit},
		{"caddy/" + issuer + "/example.test/" + units.CaddyTempPrefix + "0123456789abcdef0", false, units.InUnit},
		{"caddy/a" + tmp, false, units.InUnit},
		// a temp is a file: a folder of that name is a folder, but no key lies below it
		{"caddy/" + tmp, true, units.Structural},
		{"caddy/" + tmp + "/b", false, units.Temp},
		{"caddy/a" + tmp + "/b", false, units.InUnit},
		// names no key has: no rule names them
		{"caddy/a b.crt", false, bad},
		{"caddy/café.crt", false, bad},
		{"caddy/a\x7fb", false, bad},
		{"caddy/" + k1024 + "x", false, bad},
		{"caddy/" + seg("a", 256), false, bad},
		{"caddy/a/./b", false, bad},
		{"caddy/a/../b", false, bad},
		{"caddyx/y", false, bad},
	}
	for _, c := range cases {
		u, class, err := units.Of(c.rel, c.dir)
		if c.class == bad {
			if !errors.Is(err, units.ErrUnclassified) {
				t.Errorf("Of(%q, %v) = %+v %d %v, want ErrUnclassified", c.rel, c.dir, u, class, err)
			}
			continue
		}
		if err != nil || class != c.class {
			t.Errorf("Of(%q, %v) = %d %v, want class %d", c.rel, c.dir, class, err, c.class)
			continue
		}
		if skip := class == units.Temp || class == units.NodeLocalClass; units.Skip(c.rel, c.dir) != skip {
			t.Errorf("Skip(%q, %v) = %v, want %v", c.rel, c.dir, !skip, skip)
		}
		if class != units.InUnit {
			continue
		}
		key := strings.TrimPrefix(c.rel, "caddy/")
		if u.Kind != units.CaddyKey || u.Name != units.CaddyName(key) || u.Key != key {
			t.Errorf("Of(%q) = %+v, want the unit %s", c.rel, u, units.CaddyName(key))
		}
		if !slices.Equal(u.Roots(), []string{c.rel}) || !u.Contains(c.rel) || !u.Serving() || u.Lane() != units.LaneFast {
			t.Errorf("%s: roots %v, serving %v, lane %d", u.Name, u.Roots(), u.Serving(), u.Lane())
		}
		if units.IsTemp(c.rel) {
			t.Errorf("IsTemp(%q) = true for a key", c.rel)
		}
	}
	if got := units.CaddyName("last_clean.json"); got != "caddy/last_clean.json" {
		t.Errorf("CaddyName = %q", got)
	}
}

// The certstore's temp is a sibling of fixed length: a key
// whose last segment is 255 bytes, the longest a file name may be, is valid,
// and its temp name is 29 bytes, never the key's name plus a suffix.
func TestCaddyTempNameHasAFixedLength(t *testing.T) {
	const hex16 = "0123456789abcdef"
	for _, key := range []string{
		strings.Repeat("a", 255),
		"certificates/acme-v02.api.letsencrypt.org-directory/" + strings.Repeat("d", 251) + "/" + strings.Repeat("d", 251) + ".crt",
	} {
		if !units.ValidCaddyKey(key) {
			t.Errorf("ValidCaddyKey(%d-byte last segment) = false", len(path.Base(key)))
			continue
		}
		tmp := path.Join(path.Dir(units.CaddyName(key)), units.CaddyTempPrefix+hex16)
		if n := len(path.Base(tmp)); n != 29 {
			t.Errorf("the temp name of a %d-byte last segment is %d bytes, want 29", len(path.Base(key)), n)
		}
		if _, class, err := units.Of(tmp, false); err != nil || class != units.Temp || !units.IsTemp(tmp) {
			t.Errorf("Of(%s) = %d %v, IsTemp %v: want Temp", tmp, class, err, units.IsTemp(tmp))
		}
		if u, class, err := units.Of(units.CaddyName(key), false); err != nil || class != units.InUnit || u.Key != key {
			t.Errorf("the key itself: %+v %d %v", u, class, err)
		}
	}
}

// keyRow is a row of the key vectors the Caddy storage module reads too.
type keyRow struct {
	Key   string `json:"key"`
	Valid bool   `json:"valid"`
}

// TestCaddyKeyVectors holds ValidCaddyKey to the vectors the storage module
// shares, and the taxonomy to it: a valid key is its unit and stages under
// the node-local deny list; any other is no unit at all.
func TestCaddyKeyVectors(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "..", "caddy", "sitebinstorage", "testdata", "keys.json"))
	if err != nil {
		t.Fatal(err)
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var rows []keyRow
	if err := dec.Decode(&rows); err != nil {
		t.Fatalf("keys.json: %v", err)
	}
	// The rows the brief names are all there, with the answer it names.
	want := map[string]bool{}
	for _, k := range []string{
		"certificates/acme-v02.api.letsencrypt.org-directory/example.test/example.test.crt",
		"certificates/acme-v02.api.letsencrypt.org-directory/wildcard_.example.test/wildcard_.example.test.key",
		"acme/acme-v02.api.letsencrypt.org-directory/users/ops@sitebin.example/ops.json",
		"acme/acme-v02.api.letsencrypt.org-directory/challenge_tokens/example.test.json",
		"ocsp/example.test-abc123", "last_clean.json", "pki/authorities/local/root.crt",
	} {
		want[k] = true
	}
	for _, k := range []string{
		"Caddyfile", "locks/x.lock", "../x", "a//b", "/a", "a/", "a/./b", "a b",
		units.CaddyTempPrefix + "0123456789abcdef", "a/" + units.CaddyTempPrefix + "0123456789abcdef",
	} {
		want[k] = false
	}
	want["x.crt.sitebin-tmp-0123456789abcdef"] = true // a key that only ends in the shape
	seen := map[string]bool{}
	for _, r := range rows {
		if seen[r.Key] {
			t.Errorf("keys.json lists %q twice", r.Key)
		}
		seen[r.Key] = true
		if v, ok := want[r.Key]; ok && v != r.Valid {
			t.Errorf("keys.json: %q valid %v, the brief says %v", r.Key, r.Valid, v)
		}
	}
	for k := range want {
		if !seen[k] {
			t.Errorf("keys.json lacks %q", k)
		}
	}

	dir := t.TempDir()
	a, err := store.OpenApplier(dir, store.ApplierOptions{StagingRel: units.StagingDir, Deny: units.NodeLocal()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for _, r := range rows {
		if got := units.ValidCaddyKey(r.Key); got != r.Valid {
			t.Errorf("ValidCaddyKey(%q) = %v, want %v", r.Key, got, r.Valid)
			continue
		}
		name := units.CaddyName(r.Key)
		u, perr := units.Parse(name)
		ou, class, oerr := units.Of(name, false)
		if !r.Valid {
			if perr == nil {
				t.Errorf("Parse(%q) = %+v, want ErrBadUnit", name, u)
			}
			if oerr == nil && class == units.InUnit {
				t.Errorf("Of(%q) = the unit %s: an invalid key is no unit", name, ou.Name)
			}
			continue
		}
		if perr != nil || u.Kind != units.CaddyKey || u.Key != r.Key || !slices.Equal(u.Roots(), []string{name}) {
			t.Errorf("Parse(%q) = %+v %v", name, u, perr)
			continue
		}
		if oerr != nil || class != units.InUnit || ou.Name != name {
			t.Errorf("Of(%q) = %+v %d %v, want its own unit", name, ou, class, oerr)
		}
		// Windows refuses some printable bytes in a file name, which Caddy's
		// keys never hold; the rule stays, only this host cannot stage them.
		if runtime.GOOS == "windows" && strings.ContainsAny(r.Key, `:*?"<>|`) {
			t.Logf("row %q: Windows cannot name such a file, so its staging is not tried on this host", r.Key)
			continue
		}
		st, err := a.Stage(name, u.Roots())
		if err != nil {
			t.Errorf("Stage(%s): %v", name, err)
			continue
		}
		st.Discard()
	}
}

func TestServingAndLanes(t *testing.T) {
	id := ids.NewViewID()
	table := []struct {
		name    string
		serving bool
		lane    units.Lane
	}{
		{"site/" + id, true, units.LaneSite},
		{"site/" + id + "/stats", false, units.LaneBulk},
		{"site/" + id + "/git", false, units.LaneBulk},
		{"index/edit-index/" + id, true, units.LaneFast},
		{"zones", true, units.LaneFast},
		{"reports", false, units.LaneBulk},
		{"salts", true, units.LaneFast},
		{"secret", true, units.LaneFast},
		{"abuse-rules", false, units.LaneBulk},
		{"backup-mark", false, units.LaneBulk},
		{"cluster-ca", false, units.LaneFast},
		{"cluster-id", false, units.LaneFast},
		{"account/" + id, false, units.LaneBulk},
		{"account-index/token/k", false, units.LaneBulk},
		{"ownership", false, units.LaneBulk},
		{"billing-events", false, units.LaneBulk},
		{"license", false, units.LaneBulk},
		{"container-limits", false, units.LaneBulk},
		{"caddy/last_clean.json", true, units.LaneFast},
		{units.CaddyName("certificates/acme-v02.api.letsencrypt.org-directory/example.test/example.test.key"), true, units.LaneFast},
	}
	for _, c := range table {
		u, err := units.Parse(c.name)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if u.Serving() != c.serving || u.Lane() != c.lane {
			t.Errorf("%s: serving %v lane %d, want %v %d", c.name, u.Serving(), u.Lane(), c.serving, c.lane)
		}
	}
}

func TestWalkCoversBuild(t *testing.T) {
	dir := t.TempDir()
	featured.Build(t, dir, featured.Options{})
	root := openRoot(t, dir)
	res, err := units.Walk(root, time.Now(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unclassified) != 0 {
		t.Errorf("Unclassified = %v", res.Unclassified)
	}
	owner := map[string][]string{}
	for name := range res.Units {
		u, err := units.Parse(name)
		if err != nil {
			t.Errorf("Walk named %q: %v", name, err)
			continue
		}
		for _, e := range entriesOf(t, root, name, time.Now()) {
			if !u.Contains(e.Path) {
				t.Errorf("unit %s lists %s outside its roots", name, e.Path)
			}
			owner[e.Path] = append(owner[e.Path], name)
		}
	}
	for _, p := range disk(t, dir) {
		u, class, err := units.Of(p.rel, p.dir)
		if err != nil || class != units.InUnit {
			continue
		}
		got := owner[p.rel]
		if len(got) != 1 || got[0] != u.Name {
			t.Errorf("%s (unit %s) appears in manifests %v", p.rel, u.Name, got)
		}
	}
	// the kinds Build promises are all there
	kinds := map[units.Kind]bool{}
	for name := range res.Units {
		u, _ := units.Parse(name)
		kinds[u.Kind] = true
	}
	for _, k := range []units.Kind{units.Site, units.SiteStats, units.SiteGit, units.Index, units.Zones, units.Reports, units.Salts, units.Secret,
		units.AbuseRules, units.BackupMark, units.ClusterCA, units.ClusterID, units.Account, units.AccountIndex, units.Ownership,
		units.BillingEvents, units.License, units.ContainerLimits, units.CaddyKey} {
		if !kinds[k] {
			t.Errorf("Build produced no %s unit", k)
		}
	}
}

func TestExpiredSaltInNoManifest(t *testing.T) {
	dir := t.TempDir()
	featured.Build(t, dir, featured.Options{})
	root := openRoot(t, dir)
	now := time.Now()
	old := filepath.Join(dir, "analytics", "salts", now.UTC().AddDate(0, 0, -3).Format("2006-01-02"))
	if err := os.WriteFile(old, bytes.Repeat([]byte{7}, 32), 0o600); err != nil {
		t.Fatal(err)
	}
	with, err := units.Walk(root, now, quiet())
	if err != nil {
		t.Fatal(err)
	}
	salts := entriesOf(t, root, "salts", now)
	for _, e := range salts {
		if strings.HasSuffix(e.Path, filepath.Base(old)) {
			t.Errorf("the expired salt is listed: %s", e.Path)
		}
	}
	if len(salts) < 3 { // the folder, today, yesterday
		t.Errorf("salts entries = %+v", salts)
	}
	if err := os.Remove(old); err != nil {
		t.Fatal(err)
	}
	without, err := units.Walk(root, now, quiet())
	if err != nil {
		t.Fatal(err)
	}
	if with.Units["salts"].Digest() != without.Units["salts"].Digest() {
		t.Error("an expired salt changes the digest")
	}
	// a day later the first fresh salt is expired too, and leaves the digest
	if n := len(entriesOf(t, root, "salts", now.AddDate(0, 0, 3))); n != 1 {
		t.Errorf("three days later salts hold %d entries, want only the folder", n)
	}
}

func TestBuildObservesEveryStore(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]bool{}
	obs := func(unit string, fast bool) {
		mu.Lock()
		seen[unit] = true
		mu.Unlock()
	}
	r := featured.Build(t, t.TempDir(), featured.Options{Observe: obs})
	mu.Lock()
	defer mu.Unlock()
	want := []string{"salts"}
	for role, s := range r.Sites {
		want = append(want, store.SiteUnit(s.ViewID))
		_ = role
	}
	if len(r.Sites) != 10 {
		t.Errorf("Sites = %d roles", len(r.Sites))
	}
	for _, role := range []string{"plain", "viewer", "spa", "trusted", "private", "locked", "expired", "domains", "container", "git"} {
		if r.Sites[role] == nil {
			t.Errorf("missing role %s", role)
		}
	}
	// The enterprise stores report through OnChange; Build calls it directly.
	accountIDs, err := r.Accounts.ListIDs()
	if err != nil || len(accountIDs) != 2 {
		t.Fatalf("accounts: %v %v", accountIDs, err)
	}
	for _, id := range accountIDs {
		want = append(want, units.AccountName(id))
	}
	want = append(want, units.NameOwnership)
	for _, w := range want {
		if !seen[w] {
			t.Errorf("no change reported for %s (saw %d units)", w, len(seen))
		}
	}
}

func TestSnapshotOptionsLeaveOutJunk(t *testing.T) {
	dir := t.TempDir()
	r := featured.Build(t, dir, featured.Options{})
	before := storetest.Take(t, dir, featured.SnapshotOptions())
	r.Junk(t)
	after := storetest.Take(t, dir, featured.SnapshotOptions())
	var lost []string
	for p := range after {
		if _, ok := before[p]; !ok {
			lost = append(lost, p)
		}
	}
	slices.Sort(lost)
	for _, p := range lost {
		if !isStray(p) {
			t.Errorf("snapshot keeps junk %s", p)
		}
	}
}

// The unit table and the applier agree: every unit Build holds can be staged
// with the roots the table gives, under the node-local deny list.
func TestUnitRootsAgreeWithApplier(t *testing.T) {
	dir := t.TempDir()
	featured.Build(t, dir, featured.Options{})
	res, err := units.Walk(openRoot(t, dir), time.Now(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	a, err := store.OpenApplier(dir, store.ApplierOptions{StagingRel: units.StagingDir, Deny: units.NodeLocal()})
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	for name := range res.Units {
		u, _ := units.Parse(name)
		st, err := a.Stage(name, u.Roots())
		if err != nil {
			t.Errorf("Stage(%s, %v): %v", name, u.Roots(), err)
			continue
		}
		st.Discard()
	}
}
