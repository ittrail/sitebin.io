//go:build ee

package units_test

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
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
	for name, m := range first.Units {
		for _, e := range m.Entries {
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

func TestNodeLocalNeverAUnit(t *testing.T) {
	for _, rel := range []string{
		"cluster/cluster.json", "cluster/node/node.key", "cluster/node", "cluster/lock", "cluster/left",
		"cluster/inbox/x.json", "caddy/Caddyfile", "caddy/certificates/x", "caddy-home/x", "gitstate/empty.gitconfig", "tmp/x", "tmp",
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
	for _, rel := range []string{"cluster/ca/ca.crt", "cluster/id", "cluster/clusterx", "caddyx/y", "tmpx"} {
		if _, class, _ := units.Of(rel, false); class == units.NodeLocalClass {
			t.Errorf("%q is node-local", rel)
		}
	}
	nl := units.NodeLocal()
	nl[0] = "mutated"
	if units.NodeLocal()[0] == "mutated" {
		t.Error("NodeLocal returns its own slice")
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
	res, err := units.Walk(openRoot(t, dir), time.Now(), quiet())
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Unclassified) != 0 {
		t.Errorf("Unclassified = %v", res.Unclassified)
	}
	owner := map[string][]string{}
	for name, m := range res.Units {
		u, err := units.Parse(name)
		if err != nil {
			t.Errorf("Walk named %q: %v", name, err)
			continue
		}
		for _, e := range m.Entries {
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
		units.BillingEvents, units.License, units.ContainerLimits} {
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
	for _, e := range with.Units["salts"].Entries {
		if strings.HasSuffix(e.Path, filepath.Base(old)) {
			t.Errorf("the expired salt is listed: %s", e.Path)
		}
	}
	if len(with.Units["salts"].Entries) < 3 { // the folder, today, yesterday
		t.Errorf("salts entries = %+v", with.Units["salts"].Entries)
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
	later, err := units.Walk(root, now.AddDate(0, 0, 3), quiet())
	if err != nil {
		t.Fatal(err)
	}
	if n := len(later.Units["salts"].Entries); n != 1 {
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
