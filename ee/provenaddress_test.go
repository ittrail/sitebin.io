//go:build ee

package ee

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/ownership"
)

// An address counts for an account only once the account proved it.

func TestAnUnprovenAddressOwnsNoOfferAndNoInvitation(t *testing.T) {
	e := newGDPREnv(t)
	acc := e.oidc("sub-claims", "claimed@example.com")
	e.verify(acc, false)
	e.site("aaaaaaaaaaaaaaaaaaaaaaaaca")
	offer, err := e.p.owner.CreateOffer(ownership.Offer{Sites: []string{"aaaaaaaaaaaaaaaaaaaaaaaaca"}, From: e.acc.ID, ToEmail: "claimed@example.com", AcceptBy: time.Now().Add(48 * time.Hour), State: ownership.StateOpen}, 0)
	if err != nil {
		t.Fatal(err)
	}
	inv := e.inviteFrom(e.acc, "claimed@example.com", shareSite, ownership.StateOpen)

	raw, _ := e.gdprExport(acc)
	for _, s := range []string{offer.ID, inv.ID, "pro@example.com", shareSite} {
		if strings.Contains(raw, s) {
			t.Errorf("the export of an account with an unproven address names %q", s)
		}
	}
	if w := e.gdprDelete(acc); w.Code != 200 {
		t.Fatalf("delete = %d (%s)", w.Code, w.Body)
	}
	if got := e.offerState(offer); got != ownership.StateOpen {
		t.Errorf("offer = %s, want it still open", got)
	}
	if cur, err := e.p.owner.GetInvite(inv.ID); err != nil || cur.State != ownership.StateOpen {
		t.Errorf("invitation = %s (%v), want it still open", cur.State, err)
	}
}

func TestAnUnprovenAddressIsNotShownToOthers(t *testing.T) {
	e := newShareEnv(t)
	e.verify(e.acc, false) // pro@example.com, the sender
	if w := e.invite(takerEmail, ""); w.Code != http.StatusOK {
		t.Fatalf("invite = %d", w.Code)
	}
	e.site("aaaaaaaaaaaaaaaaaaaaaaaacb")
	e.p.notifyOffer(e.offer("aaaaaaaaaaaaaaaaaaaaaaaacb"))
	e.p.mailWG.Wait()
	mails := append(e.mailsTo(takerEmail, inviteSubject), e.mailsTo(takerEmail, "transfer")...)
	if len(mails) != 2 {
		t.Fatalf("%d mails, want the invitation and the offer", len(mails))
	}
	for _, body := range append(mails, e.dashboard(e.toCookie)) {
		if strings.Contains(body, "pro@example.com") {
			t.Errorf("the unproven address is given as the sender:\n%s", body)
		}
	}
	for _, m := range mails {
		if !strings.Contains(m, unnamedAccount) {
			t.Errorf("the mail names no sender at all:\n%s", m)
		}
	}
	e.verify(e.acc, true)
	if d := e.dashboard(e.toCookie); !strings.Contains(d, "pro@example.com") {
		t.Error("the proven address is not shown")
	}
}
