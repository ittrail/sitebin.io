//go:build ee

package account

import (
	"errors"
	"regexp"
	"strings"
	"time"
)

// Provider is how an account authenticates.
type Provider string

const (
	Local     Provider = "local"
	Google    Provider = "google"
	Microsoft Provider = "microsoft"
	OIDCProv  Provider = "oidc" // generic OIDC issuer (saas-stack, Keycloak, …)
)

var (
	ErrNotFound   = errors.New("account not found")
	ErrEmailTaken = errors.New("email already registered")
	ErrOAuthTaken = errors.New("this identity is already linked to an account")
	ErrBadEmail   = errors.New("invalid email address")
)

// Billing captures an account's state with a direct payment provider.
type Billing struct {
	Provider     string `json:"provider,omitempty"` // stripe | paddle
	Customer     string `json:"customer,omitempty"`
	Subscription string `json:"subscription,omitempty"`
	Status       string `json:"status,omitempty"` // active | canceled | past_due
}

// Plan is the last paid plan of an account and its end. Tier is what the
// account is on now; Plan says what it was on, which is needed for a while
// after the end: the plan's containers run on for a grace.
type Plan struct {
	Tier    string     `json:"tier"`
	EndedAt *time.Time `json:"ended_at,omitempty"` // when the end was seen; nil while the plan runs
	// MoneyBack is an end by refund or charge-back: nothing runs on.
	MoneyBack bool `json:"money_back,omitempty"`
}

// Account is one user record, stored as accounts/<id>/account.json.
type Account struct {
	ID            string   `json:"id"`
	Provider      Provider `json:"provider"`
	Email         string   `json:"email"`
	EmailVerified bool     `json:"email_verified"`
	OAuthSubject  string   `json:"oauth_subject,omitempty"`
	PasswordHash  string   `json:"password_hash,omitempty"` // local accounts only
	Tier          string   `json:"tier,omitempty"`
	QuotaOverride *int64   `json:"quota_override,omitempty"`
	Billing       *Billing `json:"billing,omitempty"`
	Plan          *Plan    `json:"plan,omitempty"`
	TokenVersion  int      `json:"token_version"`
	// SuspendedAt is set while the stack has the account suspended (see
	// ee/suspend.go): every way in is refused and its sites are locked.
	// Nil — every account written before suspensions existed — is active.
	SuspendedAt     *time.Time `json:"suspended_at,omitempty"`
	SuspendedReason string     `json:"suspended_reason,omitempty"`
	// UI is the account dashboard the person chose: "classic" the classic
	// pages, "workspace" the workspace interface (ee/workspace.go). Stored
	// here, not in a cookie, so the choice follows the account to every
	// device and every sign-in. Missing ("") is no choice: the instance's
	// default applies (SITEBIN_DEFAULT_UI, the workspace unless set to
	// classic). Before 2026-11-07 a return to classic was stored as "".
	UI        string    `json:"ui,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

// Suspended reports whether the account is suspended.
func (a *Account) Suspended() bool { return a != nil && a.SuspendedAt != nil }

var emailRe = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)

// normalizeEmail lowercases, trims, and validates an email address.
func normalizeEmail(e string) (string, error) {
	e = strings.ToLower(strings.TrimSpace(e))
	if len(e) > 254 || !emailRe.MatchString(e) {
		return "", ErrBadEmail
	}
	return e, nil
}
