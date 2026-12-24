//go:build ee

package billing

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/eeconfig"
)

func sign(secret, payload string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(payload))
	return hex.EncodeToString(m.Sum(nil))
}

func TestStripeWebhookVerifiesAndParses(t *testing.T) {
	s := NewStripe(eeconfig.StripeConfig{WebhookSecret: "whsec_test"})
	now := time.Unix(1_700_000_000, 0)
	body := `{"type":"checkout.session.completed","data":{"object":{"client_reference_id":"acct-1","customer":"cus_1","subscription":"sub_1","payment_status":"paid","metadata":{"account":"acct-1","tier":"pro"}}}}`
	ts := fmt.Sprintf("%d", now.Unix())
	sig := "t=" + ts + ",v1=" + sign("whsec_test", ts+"."+body)

	u, err := s.VerifyWebhook(sig, []byte(body), now)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if u.AccountID != "acct-1" || u.TierID != "pro" || u.Customer != "cus_1" || u.Status != "active" {
		t.Errorf("update wrong: %+v", u)
	}
}

func TestStripeWebhookRejectsBadSignature(t *testing.T) {
	s := NewStripe(eeconfig.StripeConfig{WebhookSecret: "whsec_test"})
	now := time.Unix(1_700_000_000, 0)
	body := `{"type":"checkout.session.completed","data":{"object":{}}}`
	ts := fmt.Sprintf("%d", now.Unix())
	// signature computed with the WRONG secret
	sig := "t=" + ts + ",v1=" + sign("whsec_WRONG", ts+"."+body)
	if _, err := s.VerifyWebhook(sig, []byte(body), now); err == nil {
		t.Fatal("bad signature accepted")
	}
	// stale timestamp
	good := "t=" + ts + ",v1=" + sign("whsec_test", ts+"."+body)
	if _, err := s.VerifyWebhook(good, []byte(body), now.Add(10*time.Minute)); err == nil {
		t.Fatal("stale timestamp accepted")
	}
}

func TestStripeSubscriptionDeletedCancels(t *testing.T) {
	s := NewStripe(eeconfig.StripeConfig{WebhookSecret: "whsec_test"})
	now := time.Unix(1_700_000_000, 0)
	body := `{"type":"customer.subscription.deleted","data":{"object":{"customer":"cus_9","metadata":{"account":"acct-9"}}}}`
	ts := fmt.Sprintf("%d", now.Unix())
	sig := "t=" + ts + ",v1=" + sign("whsec_test", ts+"."+body)
	u, err := s.VerifyWebhook(sig, []byte(body), now)
	if err != nil {
		t.Fatal(err)
	}
	if !u.Canceled || u.AccountID != "acct-9" {
		t.Errorf("cancel update wrong: %+v", u)
	}
}

// Stripe says when it was a charge-back that ended the subscription.
func TestStripeSubscriptionEndedByADispute(t *testing.T) {
	for reason, want := range map[string]bool{"payment_disputed": true, "cancellation_requested": false, "payment_failed": false} {
		u, err := parseStripeEvent([]byte(`{"type":"customer.subscription.deleted","data":{"object":{"customer":"cus_9","cancellation_details":{"reason":"` + reason + `"}}}}`))
		if err != nil || !u.Canceled || u.Disputed != want {
			t.Errorf("%s: %+v (%v), want disputed %v", reason, u, err, want)
		}
	}
}

func TestStripeIgnoredEvent(t *testing.T) {
	s := NewStripe(eeconfig.StripeConfig{WebhookSecret: "whsec_test"})
	now := time.Unix(1_700_000_000, 0)
	body := `{"type":"invoice.paid","data":{"object":{}}}`
	ts := fmt.Sprintf("%d", now.Unix())
	sig := "t=" + ts + ",v1=" + sign("whsec_test", ts+"."+body)
	_, err := s.VerifyWebhook(sig, []byte(body), now)
	if !IsIgnored(err) {
		t.Fatalf("expected ignored-event, got %v", err)
	}
}

func TestPaddleWebhookVerifiesAndParses(t *testing.T) {
	p := NewPaddle(eeconfig.PaddleConfig{WebhookSecret: "pdl_secret"})
	now := time.Unix(1_700_000_000, 0)
	body := `{"event_type":"subscription.activated","data":{"id":"sub_1","customer_id":"ctm_1","status":"active","custom_data":{"account":"acct-2","tier":"pro"}}}`
	ts := fmt.Sprintf("%d", now.Unix())
	sig := "ts=" + ts + ";h1=" + sign("pdl_secret", ts+":"+body)

	u, err := p.VerifyWebhook(sig, []byte(body), now)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if u.AccountID != "acct-2" || u.TierID != "pro" || u.Customer != "ctm_1" || u.Subscription != "sub_1" {
		t.Errorf("update wrong: %+v", u)
	}
}

func TestPaddleWebhookRejectsBadSignature(t *testing.T) {
	p := NewPaddle(eeconfig.PaddleConfig{WebhookSecret: "pdl_secret"})
	now := time.Unix(1_700_000_000, 0)
	body := `{"event_type":"subscription.activated","data":{}}`
	ts := fmt.Sprintf("%d", now.Unix())
	sig := "ts=" + ts + ";h1=" + sign("WRONG", ts+":"+body)
	if _, err := p.VerifyWebhook(sig, []byte(body), now); err == nil {
		t.Fatal("bad paddle signature accepted")
	}
}

func TestPaddleCancellation(t *testing.T) {
	p := NewPaddle(eeconfig.PaddleConfig{WebhookSecret: "pdl_secret"})
	now := time.Unix(1_700_000_000, 0)
	body := `{"event_type":"subscription.canceled","data":{"id":"sub_2","customer_id":"ctm_2","status":"canceled","custom_data":{"account":"acct-3"}}}`
	ts := fmt.Sprintf("%d", now.Unix())
	sig := "ts=" + ts + ";h1=" + sign("pdl_secret", ts+":"+body)
	u, err := p.VerifyWebhook(sig, []byte(body), now)
	if err != nil {
		t.Fatal(err)
	}
	if !u.Canceled {
		t.Errorf("cancel update wrong: %+v", u)
	}
}

// Cancellation goes to the provider's own endpoint with immediate effect, and
// a subscription the provider has already dropped counts as cancelled.
func TestStripeCancelSubscription(t *testing.T) {
	var gotMethod, gotPath, gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod, gotPath, gotAuth = r.Method, r.URL.Path, r.Header.Get("Authorization")
		switch r.URL.Path {
		case "/v1/subscriptions/sub_gone":
			w.WriteHeader(404)
		case "/v1/subscriptions/sub_bad":
			w.WriteHeader(402)
			w.Write([]byte(`{"error":{"message":"nope"}}`))
		default:
			w.Write([]byte(`{"id":"sub_1","status":"canceled"}`))
		}
	}))
	defer srv.Close()
	s := NewStripe(eeconfig.StripeConfig{SecretKey: "sk_test"})
	s.apiBase = srv.URL
	if err := s.CancelSubscription(context.Background(), Customer{Subscription: "sub_1"}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != "DELETE" || gotPath != "/v1/subscriptions/sub_1" || gotAuth != "Bearer sk_test" {
		t.Errorf("cancel request = %s %s %q", gotMethod, gotPath, gotAuth)
	}
	if err := s.CancelSubscription(context.Background(), Customer{Subscription: "sub_gone"}); err != nil {
		t.Errorf("an already-gone subscription must count as cancelled: %v", err)
	}
	if err := s.CancelSubscription(context.Background(), Customer{Subscription: "sub_bad"}); err == nil {
		t.Error("a provider refusal must be an error")
	}
	if err := s.CancelSubscription(context.Background(), Customer{}); err == nil {
		t.Error("no subscription id must be an error, not a silent success")
	}
}

func TestPaddleCancelSubscription(t *testing.T) {
	var gotMethod, gotPath, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotMethod, gotPath, gotBody = r.Method, r.URL.Path, string(b)
		if r.URL.Path == "/subscriptions/sub_gone/cancel" {
			w.WriteHeader(404)
			return
		}
		w.Write([]byte(`{"data":{"id":"sub_1","status":"canceled"}}`))
	}))
	defer srv.Close()
	p := NewPaddle(eeconfig.PaddleConfig{APIKey: "pdl"})
	p.apiBase = srv.URL
	if err := p.CancelSubscription(context.Background(), Customer{Subscription: "sub_1"}); err != nil {
		t.Fatal(err)
	}
	if gotMethod != "POST" || gotPath != "/subscriptions/sub_1/cancel" || !strings.Contains(gotBody, "immediately") {
		t.Errorf("cancel request = %s %s %s", gotMethod, gotPath, gotBody)
	}
	if err := p.CancelSubscription(context.Background(), Customer{Subscription: "sub_gone"}); err != nil {
		t.Errorf("an already-gone subscription must count as cancelled: %v", err)
	}
}

// Both providers: the signature window is a WINDOW, not a floor, and the
// event id is surfaced so the caller can drop duplicates.
func TestWebhookTimestampWindowAndEventID(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	s := NewStripe(eeconfig.StripeConfig{WebhookSecret: "whsec_test"})
	body := `{"id":"evt_123","type":"customer.subscription.deleted","data":{"object":{"customer":"cus_1"}}}`
	sigAt := func(at time.Time) string {
		ts := fmt.Sprintf("%d", at.Unix())
		return "t=" + ts + ",v1=" + sign("whsec_test", ts+"."+body)
	}
	u, err := s.VerifyWebhook(sigAt(now), []byte(body), now)
	if err != nil || u.EventID != "evt_123" {
		t.Fatalf("stripe: %v, event id %q", err, u.EventID)
	}
	if _, err := s.VerifyWebhook(sigAt(now.Add(10*time.Minute)), []byte(body), now); err == nil {
		t.Error("stripe: a timestamp ten minutes in the future was accepted")
	}
	if _, err := s.VerifyWebhook(sigAt(now.Add(-10*time.Minute)), []byte(body), now); err == nil {
		t.Error("stripe: a timestamp ten minutes in the past was accepted")
	}

	p := NewPaddle(eeconfig.PaddleConfig{WebhookSecret: "pdl_secret"})
	pbody := `{"event_id":"evt_p1","event_type":"subscription.canceled","data":{"id":"sub_2","customer_id":"ctm_2","status":"canceled"}}`
	psign := func(at time.Time) string {
		ts := fmt.Sprintf("%d", at.Unix())
		return "ts=" + ts + ";h1=" + sign("pdl_secret", ts+":"+pbody)
	}
	pu, err := p.VerifyWebhook(psign(now), []byte(pbody), now)
	if err != nil || pu.EventID != "evt_p1" {
		t.Fatalf("paddle: %v, event id %q", err, pu.EventID)
	}
	if _, err := p.VerifyWebhook(psign(now.Add(10*time.Minute)), []byte(pbody), now); err == nil {
		t.Error("paddle: a timestamp ten minutes in the future was accepted")
	}
}

// Without a secret nothing is authentic, whatever it is signed with.
func TestWebhookNeedsASecret(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	ts := fmt.Sprintf("%d", now.Unix())
	body := `{"id":"evt_1","event_id":"evt_1"}`
	if _, err := NewStripe(eeconfig.StripeConfig{}).VerifyWebhook("t="+ts+",v1="+sign("", ts+"."+body), []byte(body), now); !errors.Is(err, errBadSignature) {
		t.Errorf("stripe without a secret: err = %v, want a refused signature", err)
	}
	if _, err := NewPaddle(eeconfig.PaddleConfig{}).VerifyWebhook("ts="+ts+";h1="+sign("", ts+":"+body), []byte(body), now); !errors.Is(err, errBadSignature) {
		t.Errorf("paddle without a secret: err = %v, want a refused signature", err)
	}
}

// stripeParse signs body and runs it through VerifyWebhook.
func stripeParse(t *testing.T, body string) Update {
	t.Helper()
	s := NewStripe(eeconfig.StripeConfig{WebhookSecret: "whsec_test"})
	now := time.Unix(1_700_000_000, 0)
	ts := fmt.Sprintf("%d", now.Unix())
	u, err := s.VerifyWebhook("t="+ts+",v1="+sign("whsec_test", ts+"."+body), []byte(body), now)
	if err != nil {
		t.Fatalf("verify %s: %v", body, err)
	}
	return u
}

// A completed checkout is not a payment: with a delayed method (SEPA debit,
// bank transfer) Stripe completes the session while the money is still on its
// way, and the payment may fail. Only a paid session, or one that needs no
// payment (a trial), grants the plan; the rest records the customer and waits
// for checkout.session.async_payment_succeeded.
func TestStripeCheckoutGrantsOnlyWhenPaid(t *testing.T) {
	for _, c := range []struct {
		status string
		grant  bool
	}{
		{"paid", true},
		{"no_payment_required", true},
		{"unpaid", false},
		{"", false},
	} {
		body := `{"type":"checkout.session.completed","data":{"object":{"client_reference_id":"acct-1","customer":"cus_1","subscription":"sub_1","payment_status":"` + c.status + `","metadata":{"account":"acct-1","tier":"pro"}}}}`
		u := stripeParse(t, body)
		if u.AccountID != "acct-1" || u.Customer != "cus_1" || u.Subscription != "sub_1" || u.Canceled {
			t.Errorf("payment_status %q: update %+v", c.status, u)
		}
		if c.grant && (u.TierID != "pro" || u.Status != "active") {
			t.Errorf("payment_status %q must grant pro: %+v", c.status, u)
		}
		if !c.grant && (u.TierID != "" || u.Status != "incomplete") {
			t.Errorf("payment_status %q must grant nothing yet: %+v", c.status, u)
		}
	}
}

func TestStripeAsyncPaymentEvents(t *testing.T) {
	ok := stripeParse(t, `{"type":"checkout.session.async_payment_succeeded","data":{"object":{"client_reference_id":"acct-1","customer":"cus_1","subscription":"sub_1","payment_status":"paid","metadata":{"account":"acct-1","tier":"pro"}}}}`)
	if ok.AccountID != "acct-1" || ok.TierID != "pro" || ok.Status != "active" || ok.Canceled {
		t.Errorf("async payment succeeded must grant pro: %+v", ok)
	}
	failed := stripeParse(t, `{"type":"checkout.session.async_payment_failed","data":{"object":{"client_reference_id":"acct-1","customer":"cus_1","subscription":"sub_1","payment_status":"unpaid","metadata":{"account":"acct-1","tier":"pro"}}}}`)
	if failed.TierID != "" || failed.Status != "incomplete" || failed.Canceled {
		t.Errorf("async payment failed must grant nothing: %+v", failed)
	}
}

// A subscription that stopped being paid for must not keep its plan: a first
// payment that never arrived ends as incomplete_expired, a paused one bills
// nothing. past_due and incomplete are Stripe's retries, which end in
// canceled or unpaid.
func TestStripeSubscriptionStatuses(t *testing.T) {
	for _, c := range []struct {
		status    string
		tier      string
		downgrade bool
	}{
		{"active", "pro", false},
		{"trialing", "pro", false},
		{"past_due", "", false},
		{"incomplete", "", false},
		{"canceled", "", true},
		{"unpaid", "", true},
		{"incomplete_expired", "", true},
		{"paused", "", true},
	} {
		u := stripeParse(t, `{"type":"customer.subscription.updated","data":{"object":{"customer":"cus_1","status":"`+c.status+`","metadata":{"account":"acct-1","tier":"pro"}}}}`)
		if u.TierID != c.tier || u.Canceled != c.downgrade || u.Status != c.status {
			t.Errorf("subscription status %q: update %+v", c.status, u)
		}
	}
}

// Paddle creates a subscription only once its first transaction is paid, so
// active and trialing may grant the plan; a paused subscription bills nothing
// and must not keep it, and resuming it grants it again.
func TestPaddleSubscriptionStatuses(t *testing.T) {
	p := NewPaddle(eeconfig.PaddleConfig{WebhookSecret: "pdl_secret"})
	now := time.Unix(1_700_000_000, 0)
	parse := func(event, status string) Update {
		t.Helper()
		body := `{"event_type":"` + event + `","data":{"id":"sub_1","customer_id":"ctm_1","status":"` + status + `","custom_data":{"account":"acct-2","tier":"pro"}}}`
		ts := fmt.Sprintf("%d", now.Unix())
		u, err := p.VerifyWebhook("ts="+ts+";h1="+sign("pdl_secret", ts+":"+body), []byte(body), now)
		if err != nil {
			t.Fatalf("%s/%s: %v", event, status, err)
		}
		return u
	}
	for _, c := range []struct {
		event, status string
		tier          string
		downgrade     bool
	}{
		{"subscription.updated", "active", "pro", false},
		{"subscription.updated", "trialing", "pro", false},
		{"subscription.updated", "past_due", "", false},
		{"subscription.updated", "paused", "", true},
		{"subscription.paused", "paused", "", true},
		{"subscription.resumed", "active", "pro", false},
		{"subscription.updated", "canceled", "", true},
	} {
		u := parse(c.event, c.status)
		if u.TierID != c.tier || u.Canceled != c.downgrade {
			t.Errorf("%s %q: update %+v", c.event, c.status, u)
		}
	}
}
