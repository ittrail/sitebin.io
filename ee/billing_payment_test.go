//go:build ee

package ee

import (
	"testing"
	"time"
)

// A checkout Stripe completed while the payment is still pending (a SEPA
// debit, a bank transfer) must leave the account on its plan; the plan
// arrives with checkout.session.async_payment_succeeded, and a failed
// payment never grants it.
func TestUnpaidCheckoutGrantsNothingUntilThePaymentSucceeds(t *testing.T) {
	p := setupBilling(t)
	mux := serveMux(p)
	acc, _ := p.local.Signup("sepa@example.com", "password123", "free")
	session := func(id, typ, status string) string {
		return `{"id":"` + id + `","type":"` + typ + `","data":{"object":{"client_reference_id":"` + acc.ID + `","customer":"cus_s","subscription":"sub_s","payment_status":"` + status + `","metadata":{"account":"` + acc.ID + `","tier":"pro"}}}}`
	}
	deliver := func(body string) {
		t.Helper()
		if w := postWebhook(mux, body, stripeSigned("whsec_test", body, time.Now())); w.Code != 200 {
			t.Fatalf("delivery = %d %s", w.Code, w.Body)
		}
	}

	deliver(session("evt_done", "checkout.session.completed", "unpaid"))
	a, _ := p.accounts.ByID(acc.ID)
	if a.Tier != "free" {
		t.Fatalf("an unpaid checkout granted %q", a.Tier)
	}
	if a.Billing == nil || a.Billing.Customer != "cus_s" || a.Billing.Status != "incomplete" {
		t.Fatalf("the pending checkout was not recorded: %+v", a.Billing)
	}

	deliver(session("evt_failed", "checkout.session.async_payment_failed", "unpaid"))
	if a, _ := p.accounts.ByID(acc.ID); a.Tier != "free" {
		t.Fatalf("a failed payment granted %q", a.Tier)
	}

	deliver(session("evt_paid", "checkout.session.async_payment_succeeded", "paid"))
	if a, _ := p.accounts.ByID(acc.ID); a.Tier != "pro" || a.Billing.Status != "active" {
		t.Fatalf("a succeeded payment left tier %q, status %q", a.Tier, a.Billing.Status)
	}
}
