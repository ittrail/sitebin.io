//go:build ee

package billing

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/ittrail/sitebin.io/ee/eeconfig"
)

// failTTL is how long a failed PayGate lookup is remembered, so an outage
// neither hammers PayGate nor stalls every site creation on a slow timeout.
const failTTL = 30 * time.Second

// activeStatuses are the subscription states whose tier Sitebin honors.
// past_due keeps access during dunning.
var activeStatuses = map[string]bool{"active": true, "trialing": true, "past_due": true}

// endedStatuses are the states of a plan that is over (ErrPlanEnded). A state
// in neither list, a checkout whose first payment is open (incomplete) among
// them, says nothing about the plan the account had: it is a failed lookup.
var endedStatuses = map[string]bool{"cancelled": true, "canceled": true, "paused": true, "unpaid": true, "expired": true}

// ErrPlanEnded is TierFor's answer for a user whose plan PayGate says is not
// running any more: cancelled, refunded, charged back, paused, unpaid. It is
// a definitive answer, not a failed lookup. A plan the operator gives away in
// the stack is an active one and never gets it.
var ErrPlanEnded = errors.New("paygate: the plan has ended")

// PlanEnd is ErrPlanEnded with what PayGate says about the end.
type PlanEnd struct {
	Status string
	At     time.Time // zero when PayGate names no moment
}

func (e *PlanEnd) Error() string        { return ErrPlanEnded.Error() + " (" + e.Status + ")" }
func (e *PlanEnd) Is(target error) bool { return target == ErrPlanEnded }

// PayGate resolves a user's subscription tier from a SaaS-Stack PayGate via
// the admin-by-user-id endpoint (API key only, no user JWTs). Results are
// cached per user.
type PayGate struct {
	cfg  eeconfig.PayGateConfig
	http *http.Client
	now  func() time.Time // injectable for tests

	mu    sync.Mutex
	cache map[string]pgEntry
}

type pgEntry struct {
	tier  string
	ok    bool
	err   error
	until time.Time
}

// NewPayGate builds the client. cfg is assumed validated by eeconfig.Load.
func NewPayGate(cfg eeconfig.PayGateConfig) *PayGate {
	return &PayGate{
		cfg:   cfg,
		http:  &http.Client{Timeout: 5 * time.Second},
		now:   time.Now,
		cache: map[string]pgEntry{},
	}
}

// Name identifies the backend in logs. It is never shown to a customer: which
// processor the stack charges through is the stack's business, and surfacing it
// would create exactly the dependency this backend exists to avoid.
func (g *PayGate) Name() string { return eeconfig.BackendPayGate }

// CheckoutURL sells a tier by NAME. Sitebin never sends a provider price id,
// because it must not know one: the stack resolves the tier to whatever the
// processor it currently uses calls that price.
func (g *PayGate) CheckoutURL(ctx context.Context, c Customer, tier eeconfig.Tier, successURL, cancelURL string) (string, error) {
	if c.Subject == "" {
		// PayGate knows people by the identity the stack issued. A locally
		// authenticated account has no subscription there and never will.
		return "", fmt.Errorf("paygate checkout: account %s has no stack identity", c.AccountID)
	}
	body := map[string]string{
		"tier":        tier.ID,
		"success_url": successURL,
	}
	if cancelURL != "" {
		body["cancel_url"] = cancelURL
	}
	if c.Email != "" {
		body["customer_email"] = c.Email
	}
	var out struct {
		Data struct {
			CheckoutURL string `json:"checkoutUrl"`
		} `json:"data"`
	}
	if err := g.post(ctx, "checkout", c.Subject, body, &out); err != nil {
		var refused *paygateError
		if errors.As(err, &refused) {
			if manage := refused.manageURL(); manage != "" {
				return "", &AlreadySubscribedError{ManageURL: manage}
			}
		}
		return "", err
	}
	if out.Data.CheckoutURL == "" {
		return "", fmt.Errorf("paygate checkout: no checkout url in response")
	}
	return out.Data.CheckoutURL, nil
}

// PortalURL is where a stack user manages their subscription.
//
// It is the stack's HOSTED PLAN PAGE whenever one can be derived (an OIDC
// issuer is configured — see eeconfig.PayGateConfig.PlanURL): current plan,
// the plans it could move to, change, cancel, resume, invoices, all themed as
// Sitebin and built by nobody here. No call is made to find it; the page is
// where the stack says it is. The processor's own portal, which the stack can
// also mint, is the fallback for an instance that has PayGate without an
// issuer — and "" for a customer who has never paid, which is not an error,
// it just means the dashboard shows the plans instead.
func (g *PayGate) PortalURL(ctx context.Context, c Customer, returnURL string) (string, error) {
	if c.Subject == "" {
		return "", nil
	}
	if g.cfg.PlanURL != "" {
		return g.cfg.PlanURL, nil
	}
	body := map[string]string{}
	if returnURL != "" {
		body["return_url"] = returnURL
	}
	var out struct {
		Data struct {
			PortalURL string `json:"portal_url"`
		} `json:"data"`
	}
	if err := g.post(ctx, "billing-portal", c.Subject, body, &out); err != nil {
		return "", err
	}
	return out.Data.PortalURL, nil
}

// post calls one of the app-authenticated per-user endpoints. Sitebin acts for
// a user with its app API key; it never holds a user's stack token.
func (g *PayGate) post(ctx context.Context, action, subject string, body map[string]string, out any) error {
	payload, err := json.Marshal(body)
	if err != nil {
		return err
	}
	u := fmt.Sprintf("%s/api/v1/%s/users/%s/%s",
		g.cfg.URL, url.PathEscape(g.cfg.AppID), url.PathEscape(subject), action)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+g.cfg.APIKey)

	resp, err := g.http.Do(req)
	if err != nil {
		return fmt.Errorf("paygate %s: %w", action, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var buf bytes.Buffer
		buf.ReadFrom(io.LimitReader(resp.Body, 2048))
		return &paygateError{action: action, status: resp.StatusCode, body: buf.Bytes()}
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// paygateError is a non-2xx answer, kept whole so a caller can read the
// stack's error code where one means something other than a failure.
type paygateError struct {
	action string
	status int
	body   []byte
}

func (e *paygateError) Error() string {
	return fmt.Sprintf("paygate %s: status %d: %s", e.action, e.status, strings.TrimSpace(string(e.body)))
}

// manageURL is the page the stack names when it refuses a checkout because
// the customer already pays (409 `already_subscribed`, or `already_entitled`
// for a tier bought for good) — "" for any other answer. Only https: the
// browser is sent there.
func (e *paygateError) manageURL() string {
	if e.status != http.StatusConflict {
		return ""
	}
	var answer struct {
		Error   string `json:"error"`
		Details struct {
			ManageURL string `json:"manageUrl"`
		} `json:"details"`
	}
	if json.Unmarshal(e.body, &answer) != nil {
		return ""
	}
	if answer.Error != "already_subscribed" && answer.Error != "already_entitled" {
		return ""
	}
	u, err := url.Parse(answer.Details.ManageURL)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return ""
	}
	return u.String()
}

// TierFor returns the stack tier id for a user. Three answers name none, and
// they must not be confused:
//
//   - ErrPlanEnded: PayGate answered, and the user's plan is over.
//   - ok=false with err=nil: PayGate does not know the user (404).
//   - any other error: there was no answer. It says nothing about the plan, so
//     the caller keeps what it has stored.
func (g *PayGate) TierFor(ctx context.Context, userID string) (tier string, ok bool, err error) {
	g.mu.Lock()
	if e, hit := g.cache[userID]; hit && g.now().Before(e.until) {
		g.mu.Unlock()
		return e.tier, e.ok, e.err
	}
	g.mu.Unlock()

	return g.refresh(ctx, userID)
}

// RefreshTierFor asks PayGate now, whatever the cache holds, and replaces
// the cached answer. The dashboard uses it: a customer who has just paid on
// the stack's plan page must see the plan they paid for, not the answer
// cached before the checkout. The hot paths keep using TierFor.
func (g *PayGate) RefreshTierFor(ctx context.Context, userID string) (tier string, ok bool, err error) {
	return g.refresh(ctx, userID)
}

func (g *PayGate) refresh(ctx context.Context, userID string) (tier string, ok bool, err error) {
	tier, ok, err = g.fetch(ctx, userID)
	ttl := g.cfg.CacheTTL
	if err != nil && !errors.Is(err, ErrPlanEnded) {
		ttl = failTTL
	}
	g.mu.Lock()
	g.cache[userID] = pgEntry{tier: tier, ok: ok, err: err, until: g.now().Add(ttl)}
	g.mu.Unlock()
	return tier, ok, err
}

func (g *PayGate) fetch(ctx context.Context, userID string) (string, bool, error) {
	u := fmt.Sprintf("%s/api/v1/%s/users/%s/subscription",
		g.cfg.URL, url.PathEscape(g.cfg.AppID), url.PathEscape(userID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return "", false, err
	}
	req.Header.Set("Authorization", "Bearer "+g.cfg.APIKey)
	resp, err := g.http.Do(req)
	if err != nil {
		return "", false, fmt.Errorf("paygate: %w", err)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		// Not a plan that ended: the stack answers a user it never saw with
		// its free tier, so this is another PayGate or a wrong address.
		return "", false, nil
	case resp.StatusCode != http.StatusOK:
		return "", false, fmt.Errorf("paygate: unexpected status %d", resp.StatusCode)
	}
	var body struct {
		Data struct {
			Tier        string    `json:"tier"`
			Status      string    `json:"status"`
			CancelledAt time.Time `json:"cancelledAt"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return "", false, fmt.Errorf("paygate: decode: %w", err)
	}
	if body.Data.Tier == "" || body.Data.Status == "" {
		return "", false, errors.New("paygate: the answer names no tier and status")
	}
	switch {
	case activeStatuses[body.Data.Status]:
		return body.Data.Tier, true, nil
	case endedStatuses[body.Data.Status]:
		return "", false, &PlanEnd{Status: body.Data.Status, At: body.Data.CancelledAt}
	}
	return "", false, fmt.Errorf("paygate: the subscription's status %q says nothing about the plan", body.Data.Status)
}

// moneyBackWindow is how long before a plan's end a payment may have come
// back and still be what ended it. PayGate records the payment first and the
// end in the same breath, and may write the end again when the processor
// confirms it.
const moneyBackWindow = 24 * time.Hour

// MoneyBack reports whether a refund in full or a charge-back ended the plan.
// PayGate ends both kinds of plan with the same status, so its transactions
// are asked. A refund in part ends nothing: it is what a customer gets back
// for the unused rest of a year. A PayGate that does not offer the list
// answers no; no answer at all is an error.
func (g *PayGate) MoneyBack(ctx context.Context, userID string, end *PlanEnd) (bool, error) {
	if end.At.IsZero() {
		return false, nil // paused, unpaid: nothing came back
	}
	since := end.At.Add(-moneyBackWindow).UTC()
	for _, kind := range []string{"refund", "dispute"} {
		q := url.Values{"user_id": {userID}, "type": {kind}, "start_date": {since.Format(time.RFC3339)}}
		u := fmt.Sprintf("%s/api/v1/%s/transactions?%s", g.cfg.URL, url.PathEscape(g.cfg.AppID), q.Encode())
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return false, err
		}
		req.Header.Set("Authorization", "Bearer "+g.cfg.APIKey)
		resp, err := g.http.Do(req)
		if err != nil {
			return false, fmt.Errorf("paygate: %w", err)
		}
		var body struct {
			Data []struct {
				Description string    `json:"description"`
				Status      string    `json:"status"`
				CreatedAt   time.Time `json:"created_at"`
			} `json:"data"`
		}
		switch {
		case resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusTooManyRequests:
			resp.Body.Close()
			slog.Warn("paygate: the transactions of an ended plan could not be read; it counts as an ordinary end", "status", resp.StatusCode)
			return false, nil
		case resp.StatusCode != http.StatusOK:
			resp.Body.Close()
			return false, fmt.Errorf("paygate: transactions: unexpected status %d", resp.StatusCode)
		}
		err = json.NewDecoder(resp.Body).Decode(&body)
		resp.Body.Close()
		if err != nil {
			return false, fmt.Errorf("paygate: transactions: decode: %w", err)
		}
		for _, tx := range body.Data {
			switch {
			case tx.CreatedAt.Before(since):
			case kind == "refund" && !strings.Contains(tx.Description, "partially"),
				kind == "dispute" && (tx.Status == "open" || tx.Status == "lost"):
				return true, nil
			}
		}
	}
	return false, nil
}
