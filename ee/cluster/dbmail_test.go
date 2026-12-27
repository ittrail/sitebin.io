//go:build ee

package cluster

import (
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
)

type dbMailRig struct {
	t    *testing.T
	w    *testNode
	id   string
	clk  *fakeClock
	mail *fakeMailer
}

func newDBMailRig(t *testing.T) *dbMailRig {
	t.Helper()
	clk := newFakeClock()
	w := openWriter(t, "node-w", Options{Version: "1.2.3", Now: clk.Now})
	_, f := listMember(t, w, "node-f", "")
	r := &dbMailRig{t: t, w: w, id: f.NodeID, clk: clk, mail: &fakeMailer{}}
	w.node.SetMailer(r.mail.send)
	return r
}

// minutes lets n minutes pass, the follower reporting c in each.
func (r *dbMailRig) minutes(n int, c Currency) {
	for range n {
		r.clk.Advance(time.Minute)
		c.Role, c.ServingCurrent = "follower", true
		r.w.node.notePolledUs(r.id, PollRequest{Version: "1.2.3", Currency: &c})
		r.w.node.mailRound()
	}
}

func replicas(s ...dbreplica.Status) Currency {
	c := Currency{Databases: s, DatabaseCounts: map[dbreplica.State]int{}}
	for _, x := range s {
		c.DatabaseCounts[x.State]++
	}
	return c
}

func replica(site string, state dbreplica.State, reason dbreplica.Reason) dbreplica.Status {
	return dbreplica.Status{Site: site, Service: "db", State: state, Reason: reason}
}

func TestDatabaseMailAfterTenMinutesOnce(t *testing.T) {
	r := newDBMailRig(t)
	key := r.id + ":databases"
	bad := replicas(replica("aaaa", dbreplica.Broken, dbreplica.ReasonApplierError))
	r.minutes(10, bad)
	wantMails(t, r.mail, key, 0, "broken for 9 minutes")
	r.minutes(1, bad)
	got := wantMails(t, r.mail, key, 1, "broken for 10 minutes")
	wantIn(t, "the mail", got[0].body, "aaaa/db: "+dbreplica.ReasonApplierError.Text(), "node-f", "sitebin cluster replica off <site>")
	r.minutes(30, bad)
	wantMails(t, r.mail, key, 1, "still broken")
}

func TestDatabaseMailWhenWellAgain(t *testing.T) {
	r := newDBMailRig(t)
	key, well := r.id+":databases", r.id+":databases-well"
	good := replicas(replica("aaaa", dbreplica.Replicating, ""))
	r.minutes(11, replicas(replica("aaaa", dbreplica.Waiting, dbreplica.ReasonNoConnection)))
	wantMails(t, r.mail, key, 1, "no connection")
	// What is not known, and a replica that is only being made, say nothing.
	r.minutes(2, Currency{DatabasesUnknown: true})
	r.minutes(2, replicas(replica("aaaa", dbreplica.Seeding, "")))
	wantMails(t, r.mail, well, 0, "not well yet")
	wantMails(t, r.mail, key, 1, "not mailed twice")
	r.minutes(3, good)
	wantMails(t, r.mail, well, 1, "well again")
	r.minutes(11, replicas(replica("aaaa", dbreplica.Broken, dbreplica.ReasonDiverged)))
	wantMails(t, r.mail, key, 2, "a new episode")
}

func TestDatabaseMailForOneThatStaysBehind(t *testing.T) {
	r := newDBMailRig(t)
	key := r.id + ":databases"
	s := replica("aaaa", dbreplica.Replicating, "")
	s.Behind = 60 * time.Second
	r.minutes(20, replicas(s))
	wantMails(t, r.mail, key, 0, "60 s behind is not more than 60 s")
	s.Behind = 61 * time.Second
	r.minutes(11, replicas(s))
	got := wantMails(t, r.mail, key, 1, "behind")
	wantIn(t, "the mail", got[0].body, "aaaa/db: it is more than 1 minute behind")
}

func TestDatabaseMailHasNoServerText(t *testing.T) {
	r := newDBMailRig(t)
	const leak = "ERROR 1045 (28000): Access denied for 'root'"
	var many []dbreplica.Status
	for range 12 {
		many = append(many, replica("aaaa", dbreplica.Broken, dbreplica.Reason(leak)))
	}
	many[0].Site, many[0].Service = "x\nSubject: hi", "<b>db</b>"
	r.minutes(11, replicas(many...))
	got := wantMails(t, r.mail, r.id+":databases", 1, "broken")
	for _, bad := range []string{"Access denied", "Subject: hi", "<b>"} {
		if strings.Contains(got[0].body, bad) {
			t.Errorf("the mail has %q:\n%s", bad, got[0].body)
		}
	}
	wantIn(t, "the mail", got[0].body, "a reason this version does not know", "and 2 more")
}

func TestDatabaseMailForAHeldSite(t *testing.T) {
	clk := newFakeClock()
	o := Options{Version: "1.2.3", Now: clk.Now}
	w := openWriter(t, "node-w", o)
	m := &fakeMailer{}
	w.node.SetMailer(m.send)
	since := clk.Now()
	held := []HeldSite{{Site: "aaaa", Folder: "db", Reason: dbreplica.ReasonNoCopy, Since: since, Error: "open /secret: denied"}}
	w.node.noteHeld(held, clk.Now())
	clk.Advance(6 * time.Minute)
	w.node.mailRound()
	key := w.node.Self().NodeID + ":held"
	wantMails(t, m, key, 0, "held for 6 minutes")

	// A node that starts again counts from the record's time, not from its start.
	m2 := &fakeMailer{}
	n, err := Open(w.dir, Config{}, Options{Version: "1.2.3", Now: clk.Now, fingerprint: testFingerprint()})
	if err != nil {
		t.Fatal(err)
	}
	n.SetMailer(m2.send)
	n.noteHeld(held, clk.Now())
	clk.Advance(4 * time.Minute)
	n.mailRound()
	got := wantMails(t, m2, key, 1, "held for 10 minutes, across a restart")
	wantIn(t, "the mail", got[0].body, "aaaa/db: "+dbreplica.ReasonNoCopy.Text(),
		"sitebin cluster replica forget <site>", "sitebin cluster replica use <site> <copy>", "SITEBIN_CONTAINERS")
	if strings.Contains(got[0].body, "/secret") {
		t.Errorf("the mail has the error:\n%s", got[0].body)
	}
	clk.Advance(time.Hour)
	n.mailRound()
	wantMails(t, m2, key, 1, "once")
}

func TestTheMemoryMailNamesSiteAndLimit(t *testing.T) {
	r := newDBMailRig(t)
	key := r.id + ":memory:aaaa"
	s := replica("aaaa", dbreplica.None, dbreplica.ReasonMemoryLimit)
	s.LimitMB = 512
	r.minutes(1, replicas(s))
	got := wantMails(t, r.mail, key, 1, "given up")
	wantIn(t, "the mail", got[0].body, "aaaa/db", "512 MB", "copies the files instead", "never raises")
	r.minutes(2, Currency{DatabasesUnknown: true})
	r.minutes(20, replicas(s))
	wantMails(t, r.mail, key, 1, "once")
	wantMails(t, r.mail, r.id+":databases", 0, "it has its own mail")
}
