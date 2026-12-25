package store

import (
	"errors"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

// States of a form's webhook. "disabled", for an instance whose operator
// switched webhooks off, is computed and never stored.
const (
	WebhookPending = "pending" // waiting for the code that was posted to it
	WebhookActive  = "active"  // somebody read the code there; submissions are posted
	WebhookStopped = "stopped" // see StoppedBy; needs a new code

	WebhookStoppedByEndpoint = "endpoint" // it answered 410 Gone
)

// WebhookOldSecretFor is how long requests also carry the signature of the
// secret before a rotation, so a receiver can change over without a gap.
const WebhookOldSecretFor = 24 * time.Hour

// FormWebhook is the URL that gets a form's submissions besides the mail. It
// holds no secret: the signing secret and the verification code are derived
// from the instance secret and the two ids (forms.WebhookKeys).
type FormWebhook struct {
	URL      string `json:"url"`
	Status   string `json:"status"`
	SecretID string `json:"secret_id"`
	// CodeID names the verification code. A stop draws another one, so no code
	// from before it starts the webhook again.
	CodeID string `json:"code_id"`
	// PrevSecretID is the secret before RotatedAt, for WebhookOldSecretFor.
	PrevSecretID string     `json:"prev_secret_id,omitempty"`
	RotatedAt    *time.Time `json:"rotated_at,omitempty"`
	CreatedAt    time.Time  `json:"created_at"`
	VerifiedAt   *time.Time `json:"verified_at,omitempty"`
	StoppedAt    *time.Time `json:"stopped_at,omitempty"`
	StoppedBy    string     `json:"stopped_by,omitempty"`
}

var (
	ErrNoWebhook = errors.New("this form has no webhook")
	// ErrWebhookActive refuses a new code for a webhook that has been
	// verified.
	ErrWebhookActive = errors.New("this form's webhook is already verified")
	// ErrWebhookNotActive refuses what only a verified webhook can do.
	ErrWebhookNotActive = errors.New("this form's webhook is not verified yet")
	// ErrWebhookStale refuses a request that was decided against a webhook
	// that has changed since: it was stopped, set anew or removed, or the site
	// has another owner.
	ErrWebhookStale = errors.New("this form's webhook has changed in the meantime; load the form again")
)

// NewFormWebhook is a webhook at u with a secret of its own, waiting for its
// code. A caller tells from the secret id in the store's answer whether its
// webhook was taken or the form already had this URL.
func NewFormWebhook(u string) *FormWebhook {
	return &FormWebhook{URL: u, Status: WebhookPending, SecretID: ids.New(), CodeID: ids.New(), CreatedAt: time.Now().UTC()}
}

// SecretIDs names the secrets a request at now is signed with: the current
// one, and the one before while a receiver may still be changing over.
func (w *FormWebhook) SecretIDs(now time.Time) []string {
	out := []string{w.SecretID}
	if w.PrevSecretID != "" && w.RotatedAt != nil && now.Before(w.RotatedAt.Add(WebhookOldSecretFor)) {
		out = append(out, w.PrevSecretID)
	}
	return out
}

// setWebhook gives g the webhook want asks for: none for "", the one it has
// when the URL is the same, else a new one that waits for its code.
func (g *Form) setWebhook(want *FormWebhook) {
	switch {
	case want == nil:
	case want.URL == "":
		g.Webhook = nil
	case g.Webhook == nil || g.Webhook.URL != want.URL:
		g.Webhook = &FormWebhook{URL: want.URL, Status: WebhookPending, SecretID: want.SecretID, CodeID: want.CodeID, CreatedAt: want.CreatedAt}
	}
}

// updateWebhook runs fn on the webhook of the form with key, under the site
// lock. fn answers errFormUnchanged when there is nothing to write.
func (s *Store) updateWebhook(site *Site, key string, fn func(w *FormWebhook) error) (f Form, changed bool, err error) {
	o, err := s.begin()
	if err != nil {
		return Form{}, false, err
	}
	defer o.done()
	err = s.Update(site, func(m *Meta) error {
		_, i, ok := FindForm(*m, key)
		if !ok {
			return ErrFormNotFound
		}
		g := &m.Forms[i]
		if g.Webhook == nil {
			return ErrNoWebhook
		}
		err := fn(g.Webhook)
		f = *g
		return err
	})
	if errors.Is(err, errFormUnchanged) {
		return f, false, nil
	}
	return f, err == nil, err
}

// VerifyFormWebhook makes the webhook active: its code was read at u. The
// caller checked the code; u and codeID are what it was made for, and a
// webhook that has changed since, or was stopped, is refused.
func (s *Store) VerifyFormWebhook(site *Site, key, u, codeID string) (Form, error) {
	f, _, err := s.updateWebhook(site, key, func(w *FormWebhook) error {
		switch {
		case w.URL != u || w.CodeID != codeID || w.Status == WebhookStopped:
			return ErrWebhookStale
		case w.Status == WebhookActive:
			return errFormUnchanged
		}
		now := time.Now().UTC()
		w.Status, w.VerifiedAt, w.StoppedAt, w.StoppedBy = WebhookActive, &now, nil, ""
		return nil
	})
	return f, err
}

// RequestFormWebhookCode readies the webhook for a new code: a stopped one
// waits again, a pending one stays as it is, a verified one is refused.
// codeID is the webhook's as the caller read it.
func (s *Store) RequestFormWebhookCode(site *Site, key, codeID string) (Form, error) {
	f, _, err := s.updateWebhook(site, key, func(w *FormWebhook) error {
		switch {
		case w.CodeID != codeID:
			return ErrWebhookStale
		case w.Status == WebhookActive:
			return ErrWebhookActive
		case w.Status == WebhookPending:
			return errFormUnchanged
		}
		w.Status, w.VerifiedAt = WebhookPending, nil
		return nil
	})
	return f, err
}

// RotateFormWebhookSecret draws a new secret for a verified webhook. The one
// before keeps signing beside it for WebhookOldSecretFor. secretID is the
// webhook's as the caller read it: the answer shows the new secret, and must
// not show one to whoever managed the site before.
func (s *Store) RotateFormWebhookSecret(site *Site, key, secretID string) (Form, error) {
	f, _, err := s.updateWebhook(site, key, func(w *FormWebhook) error {
		switch {
		case w.SecretID != secretID:
			return ErrWebhookStale
		case w.Status != WebhookActive:
			return ErrWebhookNotActive
		}
		now := time.Now().UTC()
		w.PrevSecretID, w.SecretID, w.RotatedAt = w.SecretID, ids.New(), &now
		return nil
	})
	return f, err
}

// StopFormWebhook is the endpoint at u saying it is gone. A webhook that
// points elsewhere by now is left alone, like a stopped one; changed is false
// then.
func (s *Store) StopFormWebhook(site *Site, key, u string) (f Form, changed bool, err error) {
	return s.updateWebhook(site, key, func(w *FormWebhook) error {
		if w.URL != u || w.Status == WebhookStopped {
			return errFormUnchanged
		}
		now := time.Now().UTC()
		w.Status, w.StoppedBy, w.StoppedAt, w.CodeID = WebhookStopped, WebhookStoppedByEndpoint, &now, ids.New()
		return nil
	})
}

// removeWebhooks takes every form's webhook off a site that changes hands or
// gets its first owner: somebody else chose the endpoint, and its URL often
// holds an access token of theirs.
func (m *Meta) removeWebhooks() {
	for i := range m.Forms {
		m.Forms[i].Webhook = nil
	}
}
