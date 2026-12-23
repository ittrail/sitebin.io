//go:build ee

package cluster

import (
	"context"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/journal"
	"github.com/ittrail/sitebin.io/ee/cluster/repl"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// sentMail is one mail a node handed its mailer.
type sentMail struct{ key, subject, body string }

// fakeMailer is the host's operator mailer: it records every mail, and
// answers false (the host has no mailer) while fails is set.
type fakeMailer struct {
	mu    sync.Mutex
	sent  []sentMail
	fails bool
}

func (f *fakeMailer) send(key, subject, body string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sent = append(f.sent, sentMail{key, subject, body})
	return !f.fails
}

func (f *fakeMailer) setFails(on bool) {
	f.mu.Lock()
	f.fails = on
	f.mu.Unlock()
}

// keyed are the mails whose key is key.
func (f *fakeMailer) keyed(key string) []sentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sentMail
	for _, m := range f.sent {
		if m.key == key {
			out = append(out, m)
		}
	}
	return out
}

// kind are the mails whose key holds part.
func (f *fakeMailer) kind(part string) []sentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []sentMail
	for _, m := range f.sent {
		if strings.Contains(m.key, part) {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeMailer) all() []sentMail {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]sentMail(nil), f.sent...)
}

// wantMails fails unless exactly n mails were keyed key.
func wantMails(t *testing.T, m *fakeMailer, key string, n int, when string) []sentMail {
	t.Helper()
	got := m.keyed(key)
	if len(got) != n {
		t.Fatalf("%s: %d mail(s) keyed %s, want %d: %+v", when, len(got), key, n, got)
	}
	return got
}

// wantIn fails unless s holds every one of want.
func wantIn(t *testing.T, what, s string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(s, w) {
			t.Errorf("%s lacks %q:\n%s", what, w, s)
		}
	}
}

// The writer mails a member that is behind once per episode: its last
// report's lag is 5 minutes or more, or it has said for 5 minutes that it is
// not serving-current. Once it caught up, the next time it falls behind is
// a new episode.
func TestMailBehindOncePerEpisode(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "node-w", Options{Version: "1.2.3", Now: clk.Now})
	_, f := listMember(t, w, "node-f", "")
	m := &fakeMailer{}
	w.node.SetMailer(m.send)
	key := f.NodeID + ":behind"
	report := func(lag time.Duration, current bool) {
		w.node.notePolledUs(f.NodeID, PollRequest{Version: "1.2.3", Currency: &Currency{Role: "follower", ServingCurrent: current,
			Lag: lag, AppliedEpoch: 1, Applied: 120, Reasons: []string{"3 changes not applied for more than 5 s"}}})
	}
	minute := func(lag time.Duration, current bool) {
		clk.Advance(time.Minute)
		report(lag, current)
		w.node.mailRound()
	}

	report(6*time.Minute, false)
	w.node.mailRound()
	got := wantMails(t, m, key, 1, "6 minutes behind")
	if got[0].subject != "node-f is more than 5 minutes behind the writer" {
		t.Errorf("subject %q", got[0].subject)
	}
	wantIn(t, "the mail", got[0].body, "node-f is more than 5 minutes behind the writer node-w, by its last report.\n", "Applied:         1.120\n", "Lag:             6m\n",
		"Serving-current: no\n", "  - 3 changes not applied for more than 5 s\n", "sitebin cluster status")
	for i := range 30 {
		minute(7*time.Minute+time.Duration(i)*time.Minute, false)
	}
	wantMails(t, m, key, 1, "30 minutes more")
	minute(0, true) // caught up: the episode ends
	wantMails(t, m, key, 1, "caught up")
	minute(7*time.Minute, false)
	wantMails(t, m, key, 2, "behind again")

	// Not serving-current with no lag: mailed once its reports have said so
	// for 5 minutes.
	minute(0, true)
	for range 5 {
		minute(0, false)
	}
	wantMails(t, m, key, 2, "not serving-current for 4 minutes")
	minute(0, false)
	got = wantMails(t, m, key, 3, "not serving-current for 5 minutes")
	wantIn(t, "the mail", got[2].body, "Serving-current: no\n", "Lag:             0s\n")
	minute(0, true)
	minute(0, false)
	wantMails(t, m, key, 3, "not serving-current again for a minute")
}

// The writer mails a member that has not polled it for 5 minutes: from its
// last poll, or, for one that never polled this process, from when it
// joined, and never from before this writer started. A poll ends the
// episode.
func TestMailNotPolled(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "node-w", Options{Now: clk.Now})
	_, f := listMember(t, w, "node-f", "")
	// It joined a year ago, but this writer started only now: its polls of
	// the writer's earlier processes are not known here.
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error {
		for i := range s.Nodes {
			if s.Nodes[i].ID == f.NodeID {
				s.Nodes[i].JoinedAt = clk.Now().AddDate(-1, 0, 0)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	m := &fakeMailer{}
	w.node.SetMailer(m.send)
	key := f.NodeID + ":contact"
	clk.Advance(4 * time.Minute)
	w.node.mailRound()
	wantMails(t, m, key, 0, "4 minutes after the start")
	clk.Advance(2 * time.Minute)
	w.node.mailRound()
	got := wantMails(t, m, key, 1, "6 minutes after the start")
	if got[0].subject != "node-f has not polled the writer for 5 minutes" {
		t.Errorf("subject %q", got[0].subject)
	}
	wantIn(t, "the mail", got[0].body, "The writer node-w has had no poll from node-f for 5 minutes or more.", "sitebin cluster status")

	// A member listed just now counts from when it joined.
	_, g := listMember(t, w, "node-g", "")
	if _, err := w.node.store.Update(w.node.Self().NodeID, func(s *State) error {
		for i := range s.Nodes {
			if s.Nodes[i].ID == g.NodeID {
				s.Nodes[i].JoinedAt = clk.Now()
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	gkey := g.NodeID + ":contact"
	for range 30 {
		clk.Advance(time.Minute)
		w.node.mailRound()
		if len(m.keyed(gkey)) == 1 {
			break
		}
	}
	wantMails(t, m, key, 1, "while node-g waited")
	wantMails(t, m, gkey, 1, "node-g never polled")
	if since := m.keyed(gkey); len(since) == 1 {
		wantIn(t, "node-g's mail", since[0].body, "Last poll:       none since it joined at ")
	}
	wantIn(t, "node-f's mail", got[0].body, "Last poll:       none since node-w started at ")

	w.node.notePolledUs(f.NodeID, PollRequest{})
	w.node.mailRound()
	clk.Advance(4 * time.Minute)
	w.node.mailRound()
	wantMails(t, m, key, 1, "4 minutes after a poll")
	clk.Advance(2 * time.Minute)
	w.node.mailRound()
	wantMails(t, m, key, 2, "6 minutes after a poll")
}

// Each follower mails its own lost contact with the writer, once per
// episode, keyed by its own id; the writer mails none of this kind.
func TestFollowerMailsItsLossOfTheWriter(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "node-w", Options{Version: "1.2.3", Now: clk.Now})
	f := openFollower(t, w, "node-f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	f.progress = fp.get
	m := &fakeMailer{}
	f.SetMailer(m.send)
	wm := &fakeMailer{}
	w.node.SetMailer(wm.send)
	key := f.Self().NodeID + ":writer-contact"
	round := func(d time.Duration) {
		clk.Advance(d)
		f.mailRound()
		w.node.mailRound()
	}

	round(4 * time.Minute)
	wantMails(t, m, key, 0, "4 minutes without contact")
	round(2 * time.Minute)
	got := wantMails(t, m, key, 1, "6 minutes without contact")
	if got[0].subject != "node-f cannot reach the writer node-w for 5 minutes" {
		t.Errorf("subject %q", got[0].subject)
	}
	wantIn(t, "the mail", got[0].body, "node-f has had no answer from the writer node-w for 5 minutes or more.\n", "1.10",
		"it leaves rotation after 1h", "sitebin cluster promote --accept-loss", "highest position")
	for range 30 {
		round(time.Minute)
	}
	wantMails(t, m, key, 1, "30 minutes more")
	fp.set(func(p *repl.Progress) { p.Contact = clk.Now() })
	round(0)
	wantMails(t, m, key, 1, "contact back")
	round(6 * time.Minute)
	wantMails(t, m, key, 2, "lost again")

	if got := wm.kind(":writer-contact"); len(got) != 0 {
		t.Errorf("the writer mailed %d of the kind: %+v", len(got), got)
	}
	if got := m.kind(":behind"); len(got) != 0 {
		t.Errorf("the follower mailed what the writer mails: %+v", got)
	}
}

// A follower that its state names the writer, promoted before its process
// ends, mails nothing: it has no writer to lose, and it is not yet the
// writer that watches its members.
func TestPromotedFollowerMailsNothing(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "node-w", Options{Version: "1.2.3", Now: clk.Now})
	f := openFollower(t, w, "node-f", true, Options{Version: "1.2.3", Now: clk.Now})
	fp := &fakeProgress{p: currentProgress(clk.Now())}
	f.progress = fp.get
	m := &fakeMailer{}
	f.SetMailer(m.send)
	if _, err := f.store.Promote(f.Self().NodeID, PromoteOptions{Kind: KindPromote, Serve: true, Now: clk.Now(), Checked: checkedOf(t, f.dir)}); err != nil {
		t.Fatal(err)
	}
	if st := f.cur.Load(); st == nil || st.Writer != f.Self().NodeID || !f.Follower() {
		t.Fatalf("not a follower whose state names it the writer: follower %v, state %+v", f.Follower(), st)
	}
	for range 30 {
		clk.Advance(time.Minute)
		f.mailRound()
	}
	if got := m.all(); len(got) != 0 {
		t.Errorf("the promoted follower mailed %d mail(s): %+v", len(got), got)
	}
}

// Nothing is mailed before the provider hands the node its mailer, and no
// episode begins meanwhile: the first round with a mailer mails what holds
// then. A host that cannot mail is asked once per episode, not every
// round.
func TestMailWaitsForTheMailer(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "node-w", Options{Now: clk.Now})
	_, f := listMember(t, w, "node-f", "")
	key := f.NodeID + ":contact"
	clk.Advance(6 * time.Minute)
	w.node.mailRound()
	m := &fakeMailer{fails: true}
	w.node.SetMailer(m.send)
	w.node.mailRound()
	wantMails(t, m, key, 1, "the first round with a mailer")
	for range 10 {
		clk.Advance(time.Minute)
		w.node.mailRound()
	}
	wantMails(t, m, key, 1, "10 rounds more")
}

// A set-aside is mailed by the node that made it when the provider hands it
// the mailer, once: MailedAt is written in its record after the mail went
// out, and the next start sends none. A host that cannot mail leaves it
// unmarked, for the next start. Another node's set-aside, and one whose
// record cannot be read, are neither mailed nor rewritten.
func TestMailSetAsideOnceAtInit(t *testing.T) {
	clk := newFakeClock()
	var logs syncBuf
	o := Options{Now: clk.Now, Logger: slog.New(slog.NewTextHandler(&logs, nil))}
	w := openWriter(t, "node-w", o)
	self := w.node.Self().NodeID
	at := clk.Now().Add(-time.Hour)
	name := asideAt(3, at)
	unit := store.SiteUnit(ids.New())
	writeAsideRecordOf(t, w.dir, name, SetAside{Epoch: 3, AfterSeq: 120, Units: []string{unit}, Why: []string{whyJournal, whyContainers}, At: at, Node: self})
	other := asideAt(4, at)
	writeAsideRecordOf(t, w.dir, other, SetAside{Epoch: 4, AfterSeq: 7, Units: []string{unit}, Why: []string{whyJournal}, At: at, Node: ids.New()})
	broken := asideAt(5, at)
	writeAsideRecordOf(t, w.dir, broken, SetAside{})
	brokenPath := abs(w.dir, DivergedDir+"/"+broken+"/"+asideFile)
	if err := os.WriteFile(brokenPath, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	otherBefore, _ := os.ReadFile(abs(w.dir, DivergedDir+"/"+other+"/"+asideFile))

	// A host without a mailer: asked, nothing is marked.
	none := &fakeMailer{fails: true}
	w.node.SetMailer(none.send)
	if len(none.all()) != 1 {
		t.Fatalf("a host without a mailer was asked %d times, want once: %+v", len(none.all()), none.all())
	}
	if sa, err := readAside(w.dir, name); err != nil || sa.MailedAt != nil {
		t.Fatalf("the record after a mail that did not go out: %+v %v", sa, err)
	}

	m := &fakeMailer{}
	clk.Advance(time.Minute)
	w.node.SetMailer(m.send)
	got := wantMails(t, m, self+":setaside:"+name, 1, "the first start with a mailer")
	if len(m.all()) != 1 {
		t.Errorf("%d mails, want the one set-aside of this node: %+v", len(m.all()), m.all())
	}
	if got[0].subject != "node-w set aside changes after it returned" {
		t.Errorf("subject %q", got[0].subject)
	}
	wantIn(t, "the mail", got[0].body, "Epoch:           3\n", "Cut:             3.120", "Units:           1\n",
		"Why:             journal, containers\n", "Folder:          cluster/diverged/"+name+" in node-w's data folder\n",
		"kept for 30 days, then deleted")
	sa, err := readAside(w.dir, name)
	if err != nil || sa.MailedAt == nil || !sa.MailedAt.Equal(clk.Now()) || sa.Epoch != 3 || len(sa.Units) != 1 || sa.Units[0] != unit {
		t.Fatalf("the record after the mail: %+v %v", sa, err)
	}
	if b, _ := os.ReadFile(brokenPath); string(b) != "{" {
		t.Errorf("the record that cannot be read was rewritten: %q", b)
	}
	if b, _ := os.ReadFile(abs(w.dir, DivergedDir+"/"+other+"/"+asideFile)); string(b) != string(otherBefore) {
		t.Errorf("another node's record was rewritten:\n%s", b)
	}
	if n := strings.Count(logs.String(), broken); n != 1 {
		t.Errorf("the record that cannot be read is warned about %d times, want once:\n%s", n, logs.String())
	}

	// The next start of the node: nothing is left to mail.
	again, err := Open(w.dir, Config{}, Options{Now: clk.Now, Logger: quietLogger(), fingerprint: testFingerprint()})
	if err != nil {
		t.Fatal(err)
	}
	m2 := &fakeMailer{}
	again.SetMailer(m2.send)
	if len(m2.all()) != 0 {
		t.Errorf("the next start mailed %+v", m2.all())
	}
}

// Marking a set-aside mailed never meets the prune: the mark waits while
// the prune's pass holds the set-asides, and reads the record again once
// it may go on, so a folder the prune removed meanwhile is never made
// again.
func TestMailMarkNeverRacesThePrune(t *testing.T) {
	clk := newFakeClock()
	w := openWriter(t, "node-w", Options{Now: clk.Now})
	at := clk.Now().Add(-31 * 24 * time.Hour)
	old := asideAt(1, at)
	writeAsideRecordOf(t, w.dir, old, SetAside{Epoch: 1, AfterSeq: 1, Units: []string{"license"}, Why: []string{whyJournal}, At: at, Node: w.node.Self().NodeID})
	folder := abs(w.dir, DivergedDir+"/"+old)

	// The prune's pass begins: it holds the set-asides.
	asideMu.Lock()
	held := true
	defer func() {
		if held {
			asideMu.Unlock()
		}
	}()
	done := make(chan error, 1)
	go func() { done <- markAsideMailed(w.dir, old, clk.Now(), quietLogger()) }()
	select {
	case err := <-done:
		t.Fatalf("the mark went on while the prune held the set-asides (it answered %v)", err)
	case <-time.After(200 * time.Millisecond):
	}
	// The pass removes the old folder, and ends.
	if err := removeAside(folder); err != nil {
		t.Fatal(err)
	}
	held = false
	asideMu.Unlock()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the mark of a set-aside the prune removed = %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the mark did not end within 30s of the prune")
	}
	if ok, err := fileExists(folder); ok || err != nil {
		t.Fatalf("the folder the prune removed is there again after the mark (%v)", err)
	}
}

// A switchover whose outcome turns unknown is mailed by W, keyed by the
// switchover's id, and once per switchover in this process.
func TestMailUnknownHandover(t *testing.T) {
	t.Parallel()
	m := &fakeMailer{}
	s, ch, _ := unknownSetupWith(t, true, func(s *switchSetup) { s.w.node.SetMailer(m.send) })
	out := s.outcome(t, ch)
	if !errors.Is(out.err, ErrSwitchUnknown) || out.st.ID == "" {
		t.Fatalf("the switch = %+v, %v", out.st, out.err)
	}
	key := "handover:" + out.st.ID
	waitWithin(t, 30*time.Second, "the unknown outcome's mail", func() bool { return len(m.keyed(key)) > 0 })
	got := wantMails(t, m, key, 1, "the unknown outcome")
	if got[0].subject != "a switchover to node-f1 did not finish" {
		t.Errorf("subject %q", got[0].subject)
	}
	wantIn(t, "the mail", got[0].body, "node-w", "node-f1", "sitebin cluster resume", "sitebin cluster status", out.st.ID)
	s.w.node.mailUnknown(&switchRun{id: out.st.ID, target: NodeEntry{ID: s.tn.node.Self().NodeID, Name: "node-f1"}})
	wantMails(t, m, key, 1, "the same switchover again")
	if n := len(m.kind("handover:")); n != 1 {
		t.Errorf("%d switchover mails, want one", n)
	}
}

// The mail loop runs on every node Boot starts, on the node's run: the
// writer mails a member that never polls it, a follower its own lost
// contact with the writer, and the run's end ends it.
func TestMailLoopRunsOnEveryNodeUntilItsRunEnds(t *testing.T) {
	wclk, fclk := &offsetClock{}, &offsetClock{}
	wdir, waddr := t.TempDir(), freeAddr(t)
	if _, err := Init(wdir, InitOptions{Name: "node-w", Address: waddr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	writeSecret(t, wdir)
	w := bootNode(t, wdir, waddr, Options{Now: wclk.Now, testMailEvery: 20 * time.Millisecond})
	_, x := listMember(t, w, "node-x", "")
	wm := &fakeMailer{}
	w.node.SetMailer(wm.send)
	wclk.off.Add(int64(6 * time.Minute))
	waitWithin(t, 30*time.Second, "the writer's mail of a member that never polls", func() bool {
		return len(wm.keyed(x.NodeID+":contact")) == 1
	})

	fdir, faddr := t.TempDir(), freeAddr(t)
	if _, err := Join(context.Background(), fdir, joinCfg(w, newToken(t, w), "node-f", faddr), ""); err != nil {
		t.Fatal(err)
	}
	f := bootNode(t, fdir, faddr, Options{Now: fclk.Now, testMailEvery: 20 * time.Millisecond})
	if !f.node.Follower() {
		t.Fatal("not a follower")
	}
	waitWithin(t, 30*time.Second, "the follower's first contact with the writer", func() bool {
		return !f.node.Currency().LastContact.IsZero()
	})
	stopWithin(t, w, 30*time.Second)
	fm := &fakeMailer{}
	f.node.SetMailer(fm.send)
	// An answer the writer gave before it stopped is a contact when the
	// follower takes it, by the clock of that moment. So the clock moves on
	// whenever the last contact is fresh, not once.
	waitWithin(t, 30*time.Second, "the follower's mail of its lost writer", func() bool {
		if len(fm.keyed(f.node.Self().NodeID+":writer-contact")) > 0 {
			return true
		}
		if fclk.Now().Sub(f.node.Currency().LastContact) < mailWriterContact {
			fclk.off.Add(int64(6 * time.Minute))
		}
		return false
	})
	stopWithin(t, f, 30*time.Second)
}

// The mails write each threshold from its constant: whole minutes and
// hours in words, anything else as a duration.
func TestMailSpan(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{
		{mailBehind, "5 minutes"},
		{mailNoContact, "5 minutes"},
		{mailWriterContact, "5 minutes"},
		{time.Minute, "1 minute"},
		{45 * time.Minute, "45 minutes"},
		{time.Hour, "1 hour"},
		{2 * time.Hour, "2 hours"},
		{90 * time.Minute, "1h30m"},
		{90 * time.Second, "1m30s"},
		{30 * time.Second, "30s"},
	} {
		if got := mailSpan(c.d); got != c.want {
			t.Errorf("mailSpan(%v) = %q, want %q", c.d, got, c.want)
		}
	}
}

// stopWithin ends n's run and waits at most d for everything it ran, the
// mail loop included, to end.
func stopWithin(t *testing.T, n *testNode, d time.Duration) {
	t.Helper()
	n.cancel()
	select {
	case <-n.node.Done():
	case <-time.After(d):
		t.Fatalf("%s's run did not end within %v", n.node.Self().Name, d)
	}
}

// No mail names a configuration fingerprint's value, a token, the stack
// admin key, the instance secret or an address from the environment, of
// any kind this package sends.
func TestMailsNameNoSecret(t *testing.T) {
	clk := &offsetClock{}
	dir, addr := t.TempDir(), freeAddr(t)
	if _, err := Init(dir, InitOptions{Name: "node-w", Address: addr, Now: time.Now()}); err != nil {
		t.Fatal(err)
	}
	secret := writeSecret(t, dir)
	env := map[string]string{
		"SITEBIN_CLUSTER_LISTEN":  addr,
		"SITEBIN_CLUSTER_ADDRESS": addr,
		"SITEBIN_STACK_ADMIN_KEY": "sk-admin-0123456789abcdef",
		"SITEBIN_ABUSE_ALERTS_TO": "office@operator.example",
		"SITEBIN_FORMS_SMTP_HOST": "smtp.operator.example",
		"SITEBIN_FORMS_SMTP_FROM": "noreply@operator.example",
		"SITEBIN_FORMS_SMTP_PASS": "a forms password",
		"SITEBIN_SMTP_PASS":       "a mail password",
	}
	ctx, cancel := context.WithCancel(context.Background())
	n, err := Boot(ctx, dir, envOf(env), Options{Now: clk.Now, PollEvery: time.Hour, Logger: quietLogger()})
	if err != nil || n == nil {
		cancel()
		t.Fatalf("Boot = %v, %v", n, err)
	}
	t.Cleanup(func() { cancel(); <-n.Done() })
	w := &testNode{dir: dir, node: n}
	tok, _, err := CreateToken(dir, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	fdir, f := listMember(t, w, "node-f", "")
	listMember(t, w, "node-g", "")
	other := map[string]string{}
	for k, v := range env {
		other[k] = v
	}
	other["SITEBIN_SMTP_PASS"] = "another mail password"
	ffp := ConfigFingerprint(n.Self().ClusterID, envOf(other), os.ReadFile)
	n.notePolledUs(f.NodeID, PollRequest{Version: "1.2.3", Fingerprint: ffp, Currency: &Currency{Role: "follower", Lag: 6 * time.Minute,
		AppliedEpoch: 1, Applied: 3, ConfigDiffers: n.Fingerprint().Differs(ffp),
		Reasons: []string{"configuration differs from the writer's: " + strings.Join(n.Fingerprint().Differs(ffp), ", ")}}})
	name := asideAt(1, time.Now())
	writeAsideRecordOf(t, dir, name, SetAside{Epoch: 1, AfterSeq: 3, Units: []string{"license"}, Why: []string{whyJournal}, At: time.Now(), Node: n.Self().NodeID})

	m := &fakeMailer{}
	n.SetMailer(m.send)
	clk.off.Add(int64(6 * time.Minute))
	n.mailRound()
	n.mailUnknown(&switchRun{id: ids.New(), target: NodeEntry{ID: f.NodeID, Name: "node-f"}, e: 1, seq: 3})

	fn, err := Open(fdir, Config{}, Options{Now: clk.Now, Logger: quietLogger(), fingerprint: ffp})
	if err != nil {
		t.Fatal(err)
	}
	fn.progress = func() repl.Progress {
		return repl.Progress{Contact: time.Now(), Applied: journal.Position{Epoch: 1, Seq: 3}, Reconciled: true}
	}
	fn.noteWriterFingerprint(n.Self().NodeID, n.Fingerprint())
	fn.SetMailer(m.send)
	clk.off.Add(int64(6 * time.Minute))
	fn.mailRound()

	for _, part := range []string{":behind", ":contact", ":writer-contact", ":setaside:", "handover:"} {
		if len(m.kind(part)) == 0 {
			t.Errorf("no mail keyed %s*: the check would be empty", part)
		}
	}
	forbidden := map[string]string{
		"the join token":      tok,
		"the writer's peer":   n.peerToken,
		"F's peer token":      fn.peerToken,
		"the secret":          string(secret),
		"the secret in hex":   hex.EncodeToString(secret),
		"the cluster address": addr,
	}
	for _, k := range []string{"SITEBIN_STACK_ADMIN_KEY", "SITEBIN_ABUSE_ALERTS_TO", "SITEBIN_FORMS_SMTP_HOST", "SITEBIN_FORMS_SMTP_FROM",
		"SITEBIN_FORMS_SMTP_PASS", "SITEBIN_SMTP_PASS"} {
		forbidden[k] = env[k]
	}
	forbidden["F's mail password"] = other["SITEBIN_SMTP_PASS"]
	for _, fp := range []Fingerprint{n.Fingerprint(), ffp} {
		for g, v := range fp {
			forbidden["the "+g+" digest"] = v
		}
	}
	for _, mail := range m.all() {
		for what, v := range forbidden {
			if v != "" && (strings.Contains(mail.body, v) || strings.Contains(mail.subject, v) || strings.Contains(mail.key, v)) {
				t.Errorf("the mail %s names %s:\n%s\n%s", mail.key, what, mail.subject, mail.body)
			}
		}
	}
}
