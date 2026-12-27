//go:build ee

package cluster

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/containers"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

func useOf(t *testing.T, dir, stdin string, args ...string) (string, error) {
	t.Helper()
	return cliRun{stdin: stdin, deps: CommandDeps{ComposeServices: containers.ComposeServices}}.run(t, dir, append([]string{"replica", "use"}, args...)...)
}

// requireAsked requires that the site's database is to start from this copy, or from none.
func (r *keptRig) requireAsked(when, name string) {
	r.t.Helper()
	list, err := dbreplica.ListUses(r.dir, r.site)
	if err != nil {
		r.t.Fatal(err)
	}
	got := ""
	for _, u := range list {
		got += u.Copy
	}
	if got != name {
		r.t.Fatalf("%s: asked for %q, want %q", when, got, name)
	}
}

// whole gives a copy the file without which it is no database.
func (r *keptRig) whole(name string) string {
	r.t.Helper()
	putFile(r.t, copyPath(r.dir, r.site, name+"/mysql.ibd"), "the dictionary")
	return name
}

func TestUseAsksForACopy(t *testing.T) {
	t.Parallel()
	r := newKeptRig(t, false)
	name, other := r.whole(r.diverged()), r.keep("00000002", dbreplica.Kept{Why: dbreplica.ReasonReplaced, Since: r.start})

	if _, err := dbreplica.UpdateKept(r.dir, r.site, "db", name, func(k *dbreplica.Kept) { k.Lacks = "5 0" }); err != nil {
		t.Fatal(err)
	}

	for _, answer := range []string{"", "\n", "y\n", "no\n", "YES\n"} {
		if out, err := useOf(t, r.dir, answer, r.site, name); err == nil || !strings.Contains(err.Error(), "nothing changed") {
			t.Errorf("after %q: %v\n%s", answer, err, out)
		}
		r.requireAsked("after "+answer, "")
	}
	for _, args := range [][]string{nil, {r.site}, {r.site, name, "more"}, {"../x", name}, {r.site, "d-0123abcd"}, {r.site, "../" + name}, {"--force", r.site, name}} {
		if _, err := useOf(t, r.dir, "yes\n", args...); !errors.Is(err, ext.ErrUsage) {
			t.Errorf("%v: %v", args, err)
		}
	}
	for what, copy := range map[string]string{"no such copy": "kept-20260101-00000009", "one without a dictionary": other} {
		if out, err := useOf(t, r.dir, "yes\n", r.site, copy); err == nil || out != "" {
			t.Errorf("%s: %v\n%s", what, err, out)
		}
	}
	r.requireAsked("after what was refused", "")

	out, err := useOf(t, r.dir, "yes\n", "site/"+r.site, "db/"+name)
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	wantIn(t, "the question", out, "db/"+name+": ", dbreplica.ReasonDiverged.Text(), "out of use since", "it lacks the last 5 transactions", // the one
		"  db: 1 file, 19 B, last written ", "kept for 30 days", // the other
		"type yes to ", "within a minute")
	r.requireAsked("after yes", name)

	// From then on every copy stays, and nobody changes what was asked for.
	if _, err := useOf(t, r.dir, "yes\n", r.site, name); err == nil {
		t.Error("asked for twice")
	}
	if _, err := forget(t, r.dir, "yes\n", r.site, name); err == nil {
		t.Error("the copy was deleted")
	}
	r.at(60 * aDay)
	r.requireThere(name, "while it is asked for")
	r.requireThere(other, "while another one is asked for")
	r.requireAsked("after 60 days", name)

	says := func(when string, want ...string) {
		t.Helper()
		rep, err := Status(r.dir, containers.ComposeServices)
		if err != nil {
			t.Fatal(err)
		}
		var b strings.Builder
		if err := printStatus(&b, rep, time.Now()); err != nil {
			t.Fatal(err)
		}
		wantIn(t, when, b.String(), want...)
	}
	says("asked", r.site+": db/"+name+", asked for on ")
	if err := dbreplica.EndUse(r.dir, r.site, dbreplica.Request{Folder: "db", Copy: name, At: time.Now(), Failed: "the copy\nis gone"}); err != nil {
		t.Fatal(err)
	}
	says("failed", r.site+": db/"+name+", not done on ", ": the copy is gone\n", "sitebin cluster replica use <site> <copy>")
	if err := os.WriteFile(copyPath(r.dir, r.site, "use.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	says("unreadable", "cannot all be told: ", "db/use.json")
}

func TestUseIsRefused(t *testing.T) {
	t.Parallel()
	refused := func(r *keptRig, name, want string) {
		r.t.Helper()
		if out, err := useOf(r.t, r.dir, "yes\n", r.site, name); err == nil || !strings.Contains(err.Error(), want) {
			r.t.Errorf("%v, want %q\n%s", err, want, out)
		}
		r.requireAsked("after it was refused", "")
	}
	t.Run("on a follower", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, true)
		refused(r, r.whole(r.diverged()), "run this on the writer")
	})
	t.Run("for a locked site", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		name := r.whole(r.diverged())
		rewriteSite(t, r.dir, r.site, func(m *store.Meta) { m.Locked = &store.SiteLock{At: r.clk.Now(), By: store.LockByAdmin} })
		refused(r, name, "is locked")
	})
	t.Run("for a copy that was never finished", func(t *testing.T) {
		t.Parallel()
		r := newKeptRig(t, false)
		refused(r, r.whole(r.keep("00000003", dbreplica.Kept{Why: dbreplica.ReasonUnfinished, Since: r.start})), dbreplica.ReasonUnfinished.Text())
	})
	t.Run("without a cluster", func(t *testing.T) {
		t.Parallel()
		if _, err := useOf(t, t.TempDir(), "yes\n", strings.Repeat("a", 26), "kept-20260101-00000009"); !errors.Is(err, ErrNoCluster) {
			t.Errorf("%v", err)
		}
	})
}
