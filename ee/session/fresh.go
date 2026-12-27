//go:build ee

package session

import (
	"net/http"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
)

// The confirmation of a session: its owner signed in again a moment ago.
// Actions that hand over or give up everything ask for it. It is a signed
// cookie of its own, so that the session's lifetime, which every page view
// extends, says nothing about it.

// FreshCookieName is the confirmation cookie. Over TLS it carries the
// __Secure- prefix (see Manager.FreshName); __Host- would require Path=/.
const FreshCookieName = "sitebin_fresh"

// FreshTTL is how long a confirmation counts, from the sign-in it stands for.
const FreshTTL = 10 * time.Minute

// freshPath is where the actions that ask for it live.
const freshPath = "/account"

// FreshName is the confirmation cookie's name on this instance.
func (m *Manager) FreshName() string {
	if m.secure {
		return "__Secure-" + FreshCookieName
	}
	return FreshCookieName
}

func (m *Manager) freshSigner() auth.TokenSigner {
	return auth.TokenSigner{Secret: m.signer.Secret, Purpose: "fresh-sign-in"}
}

// FreshCookie returns the Set-Cookie that confirms the session of the account
// at this token version, for FreshTTL from at, when the person signed in.
func (m *Manager) FreshCookie(accountID string, version int, at time.Time) *http.Cookie {
	left := at.Add(FreshTTL).Sub(m.Now())
	return &http.Cookie{
		Name:     m.FreshName(),
		Value:    m.freshSigner().Sign(subject(accountID, version), at, FreshTTL),
		Path:     freshPath,
		MaxAge:   max(int(left.Round(time.Second).Seconds()), 1),
		HttpOnly: true,
		Secure:   m.secure,
		SameSite: http.SameSiteLaxMode,
	}
}

// Fresh reports whether the request confirms the session of the account at
// this token version.
func (m *Manager) Fresh(r *http.Request, accountID string, version int) bool {
	c, err := r.Cookie(m.FreshName())
	if err != nil {
		return false
	}
	got, ok := m.freshSigner().Parse(c.Value, m.Now())
	return ok && got == subject(accountID, version)
}
