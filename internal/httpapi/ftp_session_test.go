package httpapi

import (
	"errors"
	"os"
	"testing"

	"github.com/ittrail/sitebin.io/internal/ftp"
	"github.com/ittrail/sitebin.io/internal/store"
)

// An FTP session stands for as long as its login would be let in: a new edit
// password, a new owner, FTP switched off, a lock and a delete each end it, on
// a connection that stays open too, and an upload that was running then does
// not go in. So does a mode that keeps the site's files in another folder than
// the session's.
func TestAnFTPSessionEndsWithItsLogin(t *testing.T) {
	for name, change := range map[string]func(e *env, site *store.Site) error{
		"a new edit password": func(e *env, site *store.Site) error {
			_, err := e.st.SetEditPassword(site)
			return err
		},
		"a new owner": func(e *env, site *store.Site) error {
			return e.st.Update(site, func(m *store.Meta) error { m.OwnerAccountID = "acct-2"; return nil })
		},
		"FTP switched off": func(e *env, site *store.Site) error {
			return e.st.Update(site, func(m *store.Meta) error { m.FTPEnabled = false; return nil })
		},
		"the File viewer": func(e *env, site *store.Site) error {
			return e.st.Update(site, func(m *store.Meta) error { m.Mode = store.ModeViewer; return nil })
		},
		"a lock": func(e *env, site *store.Site) error {
			_, err := e.st.SetLock(site, &store.SiteLock{By: store.LockByAdmin})
			return err
		},
		"a delete": func(e *env, site *store.Site) error { return e.st.Delete(site) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
			c := e.createSite(t, map[string]string{"ftp": "true"}, map[string]string{"index.html": "x"})
			edit := editIDFrom(t, c.EditURL)
			ownAs(t, e, edit, "acct-1", 0)
			sess, err := e.api.FTPAuth(edit, c.EditPassword, "192.0.2.1")
			if err != nil {
				t.Fatal(err)
			}
			if sess.Stands == nil {
				t.Error("nobody asks whether the session stands")
				sess.Stands = func() error { return nil }
			}
			site, err := e.st.ByEditID(edit)
			if err != nil {
				t.Fatal(err)
			}
			// What does not touch the login leaves the session alone.
			if err := e.st.Update(site, func(m *store.Meta) error { m.Name = "new name"; return nil }); err != nil {
				t.Fatal(err)
			}
			if err := sess.Stands(); err != nil {
				t.Fatalf("a session as it began: %v", err)
			}
			put := func(name string) error {
				f, err := sess.Guard.Stage(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
				if err != nil {
					return err
				}
				if _, err := f.Write([]byte("<p>hi</p>")); err != nil {
					t.Fatal(err)
				}
				return f.Close()
			}
			if err := put("before.html"); err != nil {
				t.Fatal(err)
			}
			late, err := sess.Guard.Stage("late.html", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := late.Write([]byte("<p>late</p>")); err != nil {
				t.Fatal(err)
			}
			if err := change(e, site); err != nil {
				t.Fatal(err)
			}
			var over ftp.Over
			if err := sess.Stands(); !errors.As(err, &over) {
				t.Errorf("the session still stands: %v", err)
			}
			if err := late.Close(); err == nil {
				t.Error("the running upload went in")
			}
			if _, err := os.Stat(site.ContentDir() + "/late.html"); err == nil {
				t.Error("its file is on the site")
			}
		})
	}
}

// A session counts for the site whose edit password it began with, which opens
// no other: whoever has it keeps nobody out of another site, not even its
// owner.
func TestAnFTPSessionCountsForItsSite(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	for _, owner := range []string{"", "acct-1", "acct-1"} {
		c := e.createSite(t, map[string]string{"ftp": "true"}, nil)
		edit := editIDFrom(t, c.EditURL)
		ownAs(t, e, edit, owner, 0)
		sess, err := e.api.FTPAuth(edit, c.EditPassword, "192.0.2.1")
		if err != nil {
			t.Fatal(err)
		}
		if sess.Holder != c.ID {
			t.Errorf("owned by %q: Holder = %q, want the site's %q", owner, sess.Holder, c.ID)
		}
	}
}

// Settings that cannot be read for the moment refuse a command, and end no
// session.
func TestAnFTPSessionOutlivesAReadError(t *testing.T) {
	e := newEnv(t, map[string]string{"SITEBIN_FTP_ENABLED": "true"})
	c := e.createSite(t, map[string]string{"ftp": "true"}, nil)
	edit := editIDFrom(t, c.EditURL)
	sess, err := e.api.FTPAuth(edit, c.EditPassword, "192.0.2.1")
	if err != nil {
		t.Fatal(err)
	}
	site, err := e.st.ByEditID(edit)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(site.Dir()+"/meta.json", []byte("{"), 0o644); err != nil {
		t.Fatal(err)
	}
	var over ftp.Over
	if err := sess.Stands(); err == nil || errors.As(err, &over) {
		t.Errorf("Stands = %v, want an error that does not end the session", err)
	}
}
