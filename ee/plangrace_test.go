//go:build ee

package ee

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/billing"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/store"
)

// planStub answers as the stack's PayGate does: the subscription row, and
// the transactions an ended plan is looked up in.
type planStub struct {
	tier, status string
	endedAt      time.Time
	// money is what came back: "refund", "partial refund", "dispute".
	money string
	down  bool
	asked int
}

func (s *planStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if s.down {
		w.WriteHeader(502)
		return
	}
	if strings.HasSuffix(r.URL.Path, "/transactions") {
		s.asked++
		rows := []map[string]any{}
		kind, desc, status := "refund", "Payment refunded", "completed"
		switch s.money {
		case "partial refund":
			desc = "Payment partially refunded"
		case "dispute":
			kind, desc, status = "dispute", "Payment disputed (open)", "open"
		}
		if s.money != "" && r.URL.Query().Get("type") == kind {
			rows = append(rows, map[string]any{"type": kind, "description": desc, "status": status, "created_at": s.endedAt.Add(-time.Second).Format(time.RFC3339Nano)})
		}
		json.NewEncoder(w).Encode(map[string]any{"data": rows})
		return
	}
	data := map[string]any{"tier": s.tier, "status": s.status, "cancelledAt": nil}
	if !s.endedAt.IsZero() {
		data["cancelledAt"] = s.endedAt.Format(time.RFC3339Nano)
	}
	json.NewEncoder(w).Encode(map[string]any{"data": data})
}

func (s *planStub) end(money string) {
	s.tier, s.status, s.endedAt, s.money = "free", "cancelled", time.Now().UTC(), money
}

const containerTiers = `[{"id":"free","max_site_bytes":1000,"max_expiry_days":7},
	{"id":"pro","max_site_bytes":5000000,"max_account_bytes":9000000,"max_containers":3},
	{"id":"studio","max_site_bytes":7000000,"max_containers":20}]`

// planned is an instance with containers in its plans, and one stack account
// that pays for pro.
func planned(t *testing.T) (*provider, *planStub, string) {
	t.Helper()
	stub := &planStub{tier: "pro", status: "active"}
	srv := httptest.NewServer(stub)
	t.Cleanup(srv.Close)
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_TIERS", containerTiers)
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	t.Setenv("SITEBIN_PAYGATE_URL", srv.URL)
	t.Setenv("SITEBIN_PAYGATE_APP_ID", "sitebin")
	t.Setenv("SITEBIN_PAYGATE_API_KEY", "ssk_test_k")
	t.Setenv("SITEBIN_PAYGATE_CACHE_TTL", "1ns")
	t.Setenv("SITEBIN_OAUTH_OIDC_ISSUER", "https://auth.stack.example/api/v1/sitebin")
	t.Setenv("SITEBIN_OAUTH_OIDC_CLIENT_ID", "sitebin")
	p := newProvider()
	if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
		t.Fatal(err)
	}
	acc, err := p.accounts.CreateOAuth(account.OIDCProv, "stack-user", "customer@example.com", true, "pro")
	if err != nil {
		t.Fatal(err)
	}
	return p, stub, acc.ID
}

func wantCap(t *testing.T, p *provider, id string, want int, when string) {
	t.Helper()
	if runtime.GOOS == "windows" {
		time.Sleep(20 * time.Millisecond) // its clock can stand still past the cache's 1 ns
	}
	if n, err := p.containerCap(id); err != nil || n != want {
		t.Errorf("%s: containers = %d (%v), want %d", when, n, err, want)
	}
}

// backdate moves the recorded end of the account's plan into the past.
func backdate(t *testing.T, p *provider, id string, by time.Duration) {
	t.Helper()
	acc, err := p.accounts.ByID(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.accounts.Update(acc, func(cur *account.Account) error {
		at := cur.Plan.EndedAt.Add(-by)
		cur.Plan.EndedAt = &at
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// The containers of a plan that ended run on for the time its sites get
// (store.DowngradeGrace), whoever notices the end first: the runtime, or the
// dashboard, which puts the account on the default plan.
func TestContainersOutliveAnEndedPlanByTheGrace(t *testing.T) {
	for _, dashboardFirst := range []bool{false, true} {
		p, stub, id := planned(t)
		wantCap(t, p, id, 3, "while the plan runs")
		stub.end("")
		if dashboardFirst {
			acc, _ := p.accounts.ByID(id)
			p.syncTier(acc)
			if acc.Tier != "free" {
				t.Fatalf("stored tier = %q, want free", acc.Tier)
			}
		}
		wantCap(t, p, id, 3, "after the end")
		acc, _ := p.accounts.ByID(id)
		if got := p.effectiveTier(acc).ID; got != "free" {
			t.Errorf("the account is on %q, want free: only its containers run on", got)
		}
		p.syncTier(acc)
		p.syncTier(acc)
		backdate(t, p, id, store.DowngradeGrace-time.Minute)
		wantCap(t, p, id, 3, "just before the grace is over")
		backdate(t, p, id, 2*time.Minute)
		wantCap(t, p, id, 0, "after the grace")

		// The plan returns, and its next end has a grace of its own.
		stub.tier, stub.status, stub.endedAt = "studio", "active", time.Time{}
		wantCap(t, p, id, 20, "on a new plan")
		stub.end("")
		wantCap(t, p, id, 20, "after the new plan's end")
	}
}

// Money that went back takes the containers with it; a refund of the unused
// rest of a year does not, and neither does an end that cannot be looked up.
func TestContainersEndWithARefundedPlan(t *testing.T) {
	for _, tc := range []struct {
		money string
		want  int
	}{{"refund", 0}, {"dispute", 0}, {"partial refund", 3}} {
		p, stub, id := planned(t)
		stub.end(tc.money)
		wantCap(t, p, id, tc.want, tc.money)
		wantCap(t, p, id, tc.want, tc.money+", asked again")
		if stub.asked > 2 {
			t.Errorf("%s: transactions asked for %d times, want once for each kind", tc.money, stub.asked)
		}
	}

	// A cluster follower records nothing and answers the same.
	p, stub, id := planned(t)
	stub.end("")
	p.accounts.SetFollower(true)
	wantCap(t, p, id, 3, "on a follower")
	p.accounts.SetFollower(false)
	if acc, _ := p.accounts.ByID(id); acc.Plan != nil {
		t.Errorf("a follower recorded %+v", acc.Plan)
	}

	p, stub, id = planned(t)
	stub.down = true
	if n, err := p.containerCap(id); err == nil {
		t.Errorf("no answer from the stack: containers = %d, want an error, which stops nothing", n)
	}
}

// A change of plan that is not an end is not one here either: the operator
// or the customer put the account on it.
func TestContainersFollowAChangeOfPlanAtOnce(t *testing.T) {
	p, stub, id := planned(t)
	stub.tier = "studio"
	wantCap(t, p, id, 20, "on the larger plan")
	stub.tier = "pro"
	wantCap(t, p, id, 3, "on the smaller plan")
	stub.tier = "free"
	wantCap(t, p, id, 0, "put on the free plan")
}

// The direct backends end a plan with a webhook, with the same grace.
func TestContainersOutliveAnEndedDirectSubscription(t *testing.T) {
	for _, disputed := range []bool{false, true} {
		t.Setenv("SITEBIN_STRIPE_SECRET_KEY", "sk_test")
		t.Setenv("SITEBIN_STRIPE_WEBHOOK_SECRET", "whsec_test")
		t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
		t.Setenv("SITEBIN_TIERS", containerTiers)
		t.Setenv("SITEBIN_DEFAULT_TIER", "free")
		p := newProvider()
		if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
			t.Fatal(err)
		}
		acc, err := p.local.Signup("pay@example.com", "password123", "free")
		if err != nil {
			t.Fatal(err)
		}
		apply := func(u billing.Update) {
			t.Helper()
			u.Provider, u.AccountID = "stripe", acc.ID
			if err := p.applyBillingUpdate(u); err != nil {
				t.Fatal(err)
			}
		}
		apply(billing.Update{Subscription: "sub_1", TierID: "pro", Status: "active"})
		wantCap(t, p, acc.ID, 3, "while the plan runs")
		// Two events tell of one end.
		apply(billing.Update{Canceled: true, Status: "canceled", Disputed: disputed})
		apply(billing.Update{Canceled: true, Status: "canceled"})
		if disputed {
			wantCap(t, p, acc.ID, 0, "after a charge-back")
			continue
		}
		wantCap(t, p, acc.ID, 3, "after the end")
		backdate(t, p, acc.ID, store.DowngradeGrace+time.Minute)
		wantCap(t, p, acc.ID, 0, "after the grace")
	}
}

// The storage a project may use is the ended plan's too, or the free plan's
// cap would stop it within minutes.
func TestStorageOfAnEndedPlanCountsInTheGrace(t *testing.T) {
	p, stub, id := planned(t)
	wantCap(t, p, id, 3, "while the plan runs")
	if _, _, ok := p.keptStorage(id); ok {
		t.Error("a running plan has a grace")
	}
	stub.end("")
	wantCap(t, p, id, 3, "after the end")
	if site, acct, ok := p.keptStorage(id); !ok || site != 5000000 || acct != 9000000 {
		t.Errorf("kept storage = %d per site, %d in all (%v), want the ended plan's", site, acct, ok)
	}
	backdate(t, p, id, store.DowngradeGrace+time.Minute)
	if _, _, ok := p.keptStorage(id); ok {
		t.Error("the storage outlives the grace")
	}
}
