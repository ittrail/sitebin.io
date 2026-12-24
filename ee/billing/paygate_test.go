//go:build ee

package billing

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/eeconfig"
)

func pgServer(t *testing.T, hits *atomic.Int32, tier, status string, code int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.URL.Path != "/api/v1/sitebin/users/u-1/subscription" {
			t.Errorf("path = %q", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer ssk_test_k" {
			t.Errorf("auth = %q", got)
		}
		if code != 200 {
			w.WriteHeader(code)
			return
		}
		json.NewEncoder(w).Encode(map[string]any{
			"data": map[string]any{"tier": tier, "status": status},
		})
	}))
}

func pg(url string, ttl time.Duration) *PayGate {
	return NewPayGate(eeconfig.PayGateConfig{URL: url, AppID: "sitebin", APIKey: "ssk_test_k", CacheTTL: ttl})
}

func TestPayGateTierFor(t *testing.T) {
	cases := []struct {
		name, tier, status string
		wantTier           string
		wantOK             bool
		wantErr            error
	}{
		{"active pro", "pro", "active", "pro", true, nil},
		{"trialing", "pro", "trialing", "pro", true, nil},
		{"past due keeps access", "pro", "past_due", "pro", true, nil},
		{"canceled has ended", "pro", "canceled", "", false, ErrPlanEnded},
		{"the stack's own cancellation", "free", "cancelled", "", false, ErrPlanEnded},
		{"paused has ended", "pro", "paused", "", false, ErrPlanEnded},
		{"unpaid has ended", "pro", "unpaid", "", false, ErrPlanEnded},
		{"expired has ended", "pro", "expired", "", false, ErrPlanEnded},
		{"free user", "free", "active", "free", true, nil},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var hits atomic.Int32
			srv := pgServer(t, &hits, c.tier, c.status, 200)
			defer srv.Close()
			g := pg(srv.URL, time.Minute)
			// A second time from the cache, which must give the same answer.
			for range 2 {
				tier, ok, err := g.TierFor(context.Background(), "u-1")
				if !errors.Is(err, c.wantErr) {
					t.Fatalf("err = %v, want %v", err, c.wantErr)
				}
				if tier != c.wantTier || ok != c.wantOK {
					t.Fatalf("TierFor = (%q, %v), want (%q, %v)", tier, ok, c.wantTier, c.wantOK)
				}
			}
			if hits.Load() != 1 {
				t.Fatalf("server hits = %d, want 1: a definitive answer is cached for the normal TTL", hits.Load())
			}
		})
	}
}

// An answer without a tier or a status is no statement about the plan, and
// neither is a status that does not say it is over, like that of a checkout
// whose first payment is open: it must not read as one that has ended.
func TestPayGateUnusableAnswerIsNoAnswer(t *testing.T) {
	for _, c := range [][2]string{{"", ""}, {"pro", ""}, {"", "cancelled"}, {"pro", "incomplete"}, {"pro", "incomplete_expired"}, {"pro", "new-state"}} {
		var hits atomic.Int32
		srv := pgServer(t, &hits, c[0], c[1], 200)
		_, ok, err := pg(srv.URL, time.Minute).TierFor(context.Background(), "u-1")
		srv.Close()
		if ok || err == nil || errors.Is(err, ErrPlanEnded) {
			t.Errorf("tier %q, status %q: ok=%v err=%v, want a failed lookup", c[0], c[1], ok, err)
		}
	}
}

func TestPayGateCaches(t *testing.T) {
	var hits atomic.Int32
	srv := pgServer(t, &hits, "pro", "active", 200)
	defer srv.Close()
	g := pg(srv.URL, time.Minute)
	for i := 0; i < 3; i++ {
		if _, _, err := g.TierFor(context.Background(), "u-1"); err != nil {
			t.Fatal(err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1 (cached)", hits.Load())
	}

	// expire the cache → refetch
	g.now = func() time.Time { return time.Now().Add(2 * time.Minute) }
	if _, _, err := g.TierFor(context.Background(), "u-1"); err != nil {
		t.Fatal(err)
	}
	if hits.Load() != 2 {
		t.Fatalf("server hits after expiry = %d, want 2", hits.Load())
	}
}

func TestPayGateFailureIsCachedBriefly(t *testing.T) {
	var hits atomic.Int32
	srv := pgServer(t, &hits, "", "", 500)
	defer srv.Close()
	g := pg(srv.URL, time.Minute)
	if _, _, err := g.TierFor(context.Background(), "u-1"); err == nil {
		t.Fatal("want error on 500")
	}
	// immediate retry served from the negative cache
	if _, _, err := g.TierFor(context.Background(), "u-1"); err == nil {
		t.Fatal("want cached error")
	}
	if hits.Load() != 1 {
		t.Fatalf("server hits = %d, want 1 (failure cached)", hits.Load())
	}
	// after the failure TTL the lookup is retried
	g.now = func() time.Time { return time.Now().Add(failTTL + time.Second) }
	g.TierFor(context.Background(), "u-1")
	if hits.Load() != 2 {
		t.Fatalf("server hits after failure TTL = %d, want 2", hits.Load())
	}
}

func TestPayGateNotFoundNotHonored(t *testing.T) {
	// a 404 (user unknown to PayGate) is neither an outage nor a plan that
	// ended: ok=false without error, cached for the normal TTL.
	var hits atomic.Int32
	srv := pgServer(t, &hits, "", "", 404)
	defer srv.Close()
	tier, ok, err := pg(srv.URL, time.Minute).TierFor(context.Background(), "u-1")
	if err != nil || ok || tier != "" {
		t.Fatalf("TierFor on 404 = (%q, %v, %v), want (\"\", false, nil)", tier, ok, err)
	}
}

// TestPayGateCheckoutSellsByTierName is the test that guards the whole point of
// this backend: Sitebin must never send a provider price id, because it must
// never know one. If the stack switches processors, nothing here may change.
func TestPayGateCheckoutSellsByTierName(t *testing.T) {
	var gotPath, gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"data":{"checkoutId":"chk_1","checkoutUrl":"https://pay.example/c/1"}}`)
	}))
	defer srv.Close()

	g := NewPayGate(eeconfig.PayGateConfig{URL: srv.URL, AppID: "sitebin", APIKey: "ssk_test"})
	tier := eeconfig.Tier{ID: "pro", Price: &eeconfig.Price{
		Monthly: "9.00", Currency: "EUR",
		// Present, and it must NOT be sent: these belong to an operator's own
		// direct integration, not to the stack.
		Stripe: "price_should_not_be_sent", Paddle: "pri_should_not_be_sent",
	}}
	c := Customer{AccountID: "acct-1", Email: "u@example.com", Subject: "stack-user-9"}

	url, err := g.CheckoutURL(context.Background(), c, tier, "https://sitebin.example/ok", "https://sitebin.example/no")
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://pay.example/c/1" {
		t.Errorf("checkout url = %q", url)
	}
	if want := "/api/v1/sitebin/users/stack-user-9/checkout"; gotPath != want {
		t.Errorf("path = %q, want %q", gotPath, want)
	}
	if gotAuth != "Bearer ssk_test" {
		t.Errorf("auth = %q: paygate is called with the app key, never a user token", gotAuth)
	}
	if !strings.Contains(gotBody, `"tier":"pro"`) {
		t.Errorf("body must sell by tier name: %s", gotBody)
	}
	for _, leak := range []string{"price_should_not_be_sent", "pri_should_not_be_sent", "stripe", "paddle"} {
		if strings.Contains(gotBody, leak) {
			t.Errorf("body leaks the payment provider (%q): %s", leak, gotBody)
		}
	}
}

// A local account has no identity the stack knows, so there is nothing to sell
// it — and that must be an error rather than a request PayGate cannot answer.
func TestPayGateCheckoutRefusesAccountWithoutStackIdentity(t *testing.T) {
	g := NewPayGate(eeconfig.PayGateConfig{URL: "https://pg.example", AppID: "sitebin", APIKey: "ssk"})
	_, err := g.CheckoutURL(context.Background(), Customer{AccountID: "acct-1"},
		eeconfig.Tier{ID: "pro"}, "https://s.example/ok", "")
	if err == nil {
		t.Fatal("expected an error for an account with no stack identity")
	}
}

// A customer who already pays is answered 409 by the stack rather than sold a
// second subscription. Sitebin must hand them to the page the stack names —
// the plan page with the change preselected, or the store's — not show
// "checkout unavailable" for what is a plan change.
func TestPayGateCheckoutOfAPayingCustomerNamesWhereToChange(t *testing.T) {
	for _, code := range []string{"already_subscribed", "already_entitled"} {
		t.Run(code, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusConflict)
				io.WriteString(w, `{"error":"`+code+`","message":"x","details":{"manageUrl":"https://auth.example/apps/sitebin/plan?tier=studio&cycle=monthly","tier":"pro","source":"stripe"}}`)
			}))
			defer srv.Close()
			g := NewPayGate(eeconfig.PayGateConfig{URL: srv.URL, AppID: "sitebin", APIKey: "ssk"})
			_, err := g.CheckoutURL(context.Background(), Customer{AccountID: "a", Subject: "u"}, eeconfig.Tier{ID: "studio"}, "https://s.example/ok", "")
			var already *AlreadySubscribedError
			if !errors.As(err, &already) {
				t.Fatalf("err = %v, want an AlreadySubscribedError", err)
			}
			if already.ManageURL != "https://auth.example/apps/sitebin/plan?tier=studio&cycle=monthly" {
				t.Errorf("ManageURL = %q", already.ManageURL)
			}
		})
	}
}

// Anything else stays an error: another conflict, a page that is not https,
// a stack that is down.
func TestPayGateCheckoutOtherFailuresStayErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"another conflict": {409, `{"error":"something_else","details":{"manageUrl":"https://auth.example/x"}}`},
		"no manage url":    {409, `{"error":"already_subscribed","details":{"tier":"pro"}}`},
		"not https":        {409, `{"error":"already_subscribed","details":{"manageUrl":"javascript:alert(1)"}}`},
		"stack down":       {502, `bad gateway`},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				io.WriteString(w, tc.body)
			}))
			defer srv.Close()
			g := NewPayGate(eeconfig.PayGateConfig{URL: srv.URL, AppID: "sitebin", APIKey: "ssk"})
			_, err := g.CheckoutURL(context.Background(), Customer{AccountID: "a", Subject: "u"}, eeconfig.Tier{ID: "studio"}, "https://s.example/ok", "")
			if err == nil {
				t.Fatal("want an error")
			}
			var already *AlreadySubscribedError
			if errors.As(err, &already) {
				t.Fatalf("err = %v must not send anyone anywhere", err)
			}
		})
	}
}

// What ended a plan is looked up in PayGate's transactions.
func TestPayGateMoneyBack(t *testing.T) {
	at := time.Now().UTC().Truncate(time.Second)
	tx := func(desc, status string, when time.Time) map[string]any {
		return map[string]any{"description": desc, "status": status, "created_at": when.Format(time.RFC3339Nano)}
	}
	none := map[string][]map[string]any{}
	for name, c := range map[string]struct {
		rows map[string][]map[string]any
		code int
		at   time.Time
		want bool
		err  bool
	}{
		"nothing came back":           {rows: none, code: 200, at: at},
		"refunded in full":            {rows: map[string][]map[string]any{"refund": {tx("Payment refunded", "completed", at)}}, code: 200, at: at, want: true},
		"refunded in part":            {rows: map[string][]map[string]any{"refund": {tx("Payment partially refunded", "completed", at)}}, code: 200, at: at},
		"an old refund":               {rows: map[string][]map[string]any{"refund": {tx("Payment refunded", "completed", at.Add(-40*24*time.Hour))}}, code: 200, at: at},
		"charged back":                {rows: map[string][]map[string]any{"dispute": {tx("Payment disputed (open)", "open", at)}}, code: 200, at: at, want: true},
		"an inquiry of the bank":      {rows: map[string][]map[string]any{"dispute": {tx("Payment disputed (inquiry)", "inquiry", at)}}, code: 200, at: at},
		"a dispute that was won":      {rows: map[string][]map[string]any{"dispute": {tx("Payment disputed (won)", "won", at)}}, code: 200, at: at},
		"no moment, nothing is asked": {rows: none, code: 500},
		"no such list":                {rows: none, code: 404, at: at},
		"no permission":               {rows: none, code: 403, at: at},
		"busy":                        {rows: none, code: 429, at: at, err: true},
		"down":                        {rows: none, code: 502, at: at, err: true},
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.URL.Path != "/api/v1/sitebin/transactions" || q.Get("user_id") != "u-1" || r.Header.Get("Authorization") != "Bearer ssk_test_k" {
					t.Errorf("asked %s", r.URL)
				}
				if since, err := time.Parse(time.RFC3339, q.Get("start_date")); err != nil || !strings.HasSuffix(q.Get("start_date"), "Z") || !since.Before(at) {
					t.Errorf("start_date = %q", q.Get("start_date"))
				}
				if c.code != 200 {
					w.WriteHeader(c.code)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"data": c.rows[q.Get("type")]})
			}))
			defer srv.Close()
			got, err := pg(srv.URL, time.Minute).MoneyBack(context.Background(), "u-1", &PlanEnd{Status: "cancelled", At: c.at})
			if got != c.want || (err != nil) != c.err {
				t.Errorf("MoneyBack = %v, %v; want %v, error %v", got, err, c.want, c.err)
			}
		})
	}
}
