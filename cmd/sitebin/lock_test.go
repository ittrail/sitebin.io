package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/store"
)

func cliStore(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.New(t.TempDir(), "sitebin.example", 1<<20, 100)
	if err != nil {
		t.Fatal(err)
	}
	st.SetDomainVerifier(store.TrustingVerifier{}, "sitebin.example")
	return st
}

func TestCLILockAndUnlock(t *testing.T) {
	st := cliStore(t)
	site, _, _ := st.Create()
	if err := st.AddDomain(site, "bank-login.example.org"); err != nil {
		t.Fatal(err)
	}

	// By domain, the handle an abuse report usually carries.
	var out bytes.Buffer
	if err := lockSite(st, &out, "bank-login.example.org", "phishing, reported by Hetzner"); err != nil {
		t.Fatalf("lock: %v", err)
	}
	if !strings.Contains(out.String(), "locked site "+site.ViewID+": phishing, reported by Hetzner") {
		t.Errorf("lock output = %q", out.String())
	}
	got, _ := st.ByViewID(site.ViewID)
	if l := got.Meta.Locked; l == nil || l.By != store.LockByAdmin || l.Reason != "phishing, reported by Hetzner" {
		t.Fatalf("lock = %+v", l)
	}

	// By edit id; the expiry, long past, is announced as what applies again.
	past := time.Now().Add(-72 * time.Hour)
	st.Update(got, func(m *store.Meta) error { m.ExpiresAt = &past; return nil })
	out.Reset()
	if err := unlockSite(st, &out, site.EditID); err != nil {
		t.Fatalf("unlock: %v", err)
	}
	if !strings.Contains(out.String(), "unlocked site "+site.ViewID) || !strings.Contains(out.String(), "next sweep deletes") {
		t.Errorf("unlock output = %q", out.String())
	}
	if got, _ := st.ByViewID(site.ViewID); got.Meta.IsLocked() {
		t.Fatal("still locked")
	}
	out.Reset()
	if err := unlockSite(st, &out, site.ViewID); err != nil || !strings.Contains(out.String(), "was not locked") {
		t.Errorf("unlock of an unlocked site = %v %q", err, out.String())
	}

	if err := lockSite(st, &out, "nosuch.example.org", ""); err == nil {
		t.Error("locking an unknown site succeeded")
	}
}

// Locking a site a suspension locked makes it the operator's own hold.
func TestCLILockTurnsAnAccountLockIntoTheOperators(t *testing.T) {
	st := cliStore(t)
	site, _, _ := st.Create()
	st.SetLock(site, &store.SiteLock{Reason: "suspended", By: store.LockByAccount})
	if err := lockSite(st, &bytes.Buffer{}, site.ViewID, ""); err != nil {
		t.Fatal(err)
	}
	if got, _ := st.ByViewID(site.ViewID); got.Meta.Locked.By != store.LockByAdmin {
		t.Errorf("lock = %+v", got.Meta.Locked)
	}
}

// A lock is an evidence hold: the takedown command needs --force for it.
func TestCLIDeleteOfALockedSiteNeedsForce(t *testing.T) {
	st := cliStore(t)
	site, _, _ := st.Create()
	st.SetLock(site, &store.SiteLock{Reason: "evidence", By: store.LockByAdmin})

	err := deleteSite(st, &bytes.Buffer{}, site.ViewID, false)
	if err == nil || !strings.Contains(err.Error(), "--force") || !strings.Contains(err.Error(), "evidence") {
		t.Fatalf("delete without --force = %v", err)
	}
	if _, err := st.ByViewID(site.ViewID); err != nil {
		t.Fatal("the locked site was deleted without --force")
	}
	var out bytes.Buffer
	if err := deleteSite(st, &out, site.ViewID, true); err != nil {
		t.Fatalf("delete --force: %v", err)
	}
	if _, err := st.ByViewID(site.ViewID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("site after delete --force: %v", err)
	}

	// An unlocked site needs no flag, as before.
	open, _, _ := st.Create()
	if err := deleteSite(st, &bytes.Buffer{}, open.ViewID, false); err != nil {
		t.Fatalf("delete of an unlocked site: %v", err)
	}
}

func TestCLIForceFlagStandsAnywhere(t *testing.T) {
	for _, args := range [][]string{{"--force", "x"}, {"x", "--force"}, {"-f", "x"}} {
		force, rest := forceFlag(args)
		if !force || len(rest) != 1 || rest[0] != "x" {
			t.Errorf("forceFlag(%v) = %v %v", args, force, rest)
		}
	}
	if force, rest := forceFlag([]string{"x"}); force || len(rest) != 1 {
		t.Errorf("no flag: %v %v", force, rest)
	}
}

func TestCLIListShowsTheLock(t *testing.T) {
	st := cliStore(t)
	locked, _, _ := st.Create()
	open, _, _ := st.Create()
	st.SetLock(locked, &store.SiteLock{Reason: "phishing", By: store.LockByAdmin})

	var out bytes.Buffer
	if err := listSites(st, &out); err != nil {
		t.Fatal(err)
	}
	text := out.String()
	for _, line := range strings.Split(text, "\n") {
		switch {
		case strings.HasPrefix(line, locked.ViewID) && !strings.Contains(line, "LOCKED"):
			t.Errorf("the locked site's row does not say so: %q", line)
		case strings.HasPrefix(line, open.ViewID) && strings.Contains(line, "LOCKED"):
			t.Errorf("the open site's row says locked: %q", line)
		}
	}
	if !strings.Contains(text, "by admin: phishing") || !strings.Contains(text, "2 site(s), 1 locked.") {
		t.Errorf("list = %s", text)
	}
}

// A site whose delete is not finished is listed as deleted, not as locked by
// somebody, and the takedown goes on with it without --force.
func TestCLIUnfinishedDelete(t *testing.T) {
	st := cliStore(t)
	site, _, _ := st.Create()
	if err := st.Update(site, func(m *store.Meta) error {
		m.Locked = &store.SiteLock{At: time.Now(), By: store.LockByDelete, Reason: "not everything could be removed yet: app/var"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := listSites(st, &out); err != nil {
		t.Fatal(err)
	}
	if s := out.String(); !strings.Contains(s, " DELETED ") || !strings.Contains(s, "removed yet: app/var") ||
		!strings.Contains(s, "1 site(s), 0 locked, 1 deleted with files that could not be removed.") {
		t.Errorf("list = %s", s)
	}
	if err := unlockSite(st, &out, site.ViewID); !errors.Is(err, store.ErrRemains) {
		t.Errorf("unlock = %v", err)
	}
	if err := deleteSite(st, &out, site.ViewID, false); err != nil {
		t.Errorf("delete = %v", err)
	}
	if _, err := st.ByViewID(site.ViewID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the site is still there: %v", err)
	}
}

// A site's folder without a meta.json is listed with what is known of it, and
// removed only on the operator's word, unless a delete surely left it.
func TestCLIFolderWithoutMeta(t *testing.T) {
	st := cliStore(t)
	st.Create() // stays: with no site left, all of them would pass for missing
	site, _, _ := st.Create()
	if err := errors.Join(os.Remove(filepath.Join(site.Dir(), "meta.json")), os.WriteFile(filepath.Join(site.ContentDir(), "a.txt"), nil, 0o644)); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := listSites(st, &out); err != nil || !strings.Contains(out.String(), site.ViewID+"  no meta.json") {
		t.Errorf("list = %v, %s", err, out.String())
	}
	if err := deleteSite(st, &out, site.ViewID, false); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Errorf("delete without --force = %v", err)
	}
	if _, err := os.Lstat(filepath.Join(site.ContentDir(), "a.txt")); err != nil {
		t.Fatalf("its file is gone: %v", err)
	}
	if err := deleteSite(st, &out, site.ViewID, true); err != nil {
		t.Errorf("delete --force = %v", err)
	}
	if _, err := os.Lstat(site.Dir()); !os.IsNotExist(err) {
		t.Errorf("the folder is still there: %v", err)
	}
	if err := deleteSite(st, &out, site.ViewID, true); err == nil || !strings.Contains(err.Error(), "no site found") {
		t.Errorf("delete of nothing = %v", err)
	}
}
