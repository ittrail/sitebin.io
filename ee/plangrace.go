//go:build ee

package ee

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/billing"
	"github.com/ittrail/sitebin.io/ee/eeconfig"
	"github.com/ittrail/sitebin.io/internal/store"
)

// planGrace is how long the containers of a plan that ended run on: what its
// sites get before they expire.
const planGrace = store.DowngradeGrace

// trackPlan keeps acc.Plan, the record of the last paid plan, in step with
// what the stack just answered: t is the tier it resolved to, end is set when
// the plan is over. The runtime and the dashboard both call it, whoever sees
// a change first, so an end is on record before anything acts on it.
//
// An end is recorded once, with its moment and with whether the money went
// back. When that cannot be asked right now the answer is an error, and the
// caller leaves everything as it is until it can.
func (p *provider) trackPlan(acc *account.Account, t eeconfig.Tier, end *billing.PlanEnd) error {
	if !p.paygateGoverns(acc) {
		return nil // the direct backends' webhooks write the record
	}
	var next *account.Plan
	switch {
	case end == nil && t.ID == p.cfg.DefaultTier:
		return nil // put on the default plan, or never on another: no end of a plan
	case end == nil:
		if acc.Plan != nil && acc.Plan.Tier == t.ID && acc.Plan.EndedAt == nil {
			return nil
		}
		next = &account.Plan{Tier: t.ID}
	case acc.Plan != nil && acc.Plan.EndedAt != nil:
		return nil
	default:
		// An account from before the record names its plan in its tier.
		tier := acc.Tier
		if acc.Plan != nil {
			tier = acc.Plan.Tier
		}
		if tier == "" || tier == p.cfg.DefaultTier {
			return nil
		}
		back, err := p.paygate.MoneyBack(context.Background(), acc.OAuthSubject, end)
		if err != nil {
			return fmt.Errorf("why the plan of %s ended: %w", acc.ID, err)
		}
		now := time.Now().UTC()
		next = &account.Plan{Tier: tier, EndedAt: &now, MoneyBack: back}
		slog.Info("a paid plan has ended", "account", acc.ID, "tier", tier, "status", end.Status, "money_back", back)
	}
	err := p.accounts.Update(acc, func(cur *account.Account) error {
		if next.EndedAt == nil || cur.Plan == nil || cur.Plan.EndedAt == nil {
			cur.Plan = next
		}
		return nil
	})
	if errors.Is(err, account.ErrFollower) {
		acc.Plan = next // for this answer; the writer records it
		return nil
	}
	return err
}

// keptPlan is the tier whose containers acc still runs although its plan has
// ended. An end that took the money back keeps nothing. A tier the
// configuration no longer has is an error, never "nothing kept".
func (p *provider) keptPlan(acc *account.Account) (eeconfig.Tier, bool, error) {
	pl := acc.Plan
	if pl == nil || pl.EndedAt == nil || pl.MoneyBack || !time.Now().Before(pl.EndedAt.Add(planGrace)) {
		return eeconfig.Tier{}, false, nil
	}
	t, ok := p.cfg.Tier(pl.Tier)
	if !ok {
		return eeconfig.Tier{}, false, fmt.Errorf("%w: the plan of %s that ended was %q", errUnknownTier, acc.ID, pl.Tier)
	}
	return t, true, nil
}

// keptStorage is the storage the containers of an account may use while its
// ended plan's grace runs: that plan's caps for one site and for the account,
// 0 for none. ok is false when the site's own caps count.
func (p *provider) keptStorage(owner string) (site, total int64, ok bool) {
	acc, err := p.accounts.ByID(owner)
	if err != nil {
		return 0, 0, false
	}
	t, ok, err := p.keptPlan(acc)
	if err != nil || !ok {
		return 0, 0, false
	}
	return t.MaxSiteBytes, t.MaxAccountBytes, true
}
