package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

const hookURL = "https://hooks.example.com/contact?k=1"

// hookedForm is a form with a webhook that waits for its code.
func hookedForm(t *testing.T, s *Store, site *Site) Form {
	t.Helper()
	f, err := s.AddForm(site, Form{Name: "Contact", Recipient: "a@example.com", Webhook: NewFormWebhook(hookURL)}, 10)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func verified(t *testing.T, s *Store, site *Site, f Form) Form {
	t.Helper()
	g, err := s.VerifyFormWebhook(site, f.Key, f.Webhook.URL, f.Webhook.CodeID)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func TestFormWebhookStartsPending(t *testing.T) {
	s, site := formSite(t)
	f := hookedForm(t, s, site)
	w := f.Webhook
	if w == nil || w.URL != hookURL || w.Status != WebhookPending || w.SecretID == "" || w.CodeID == "" || w.CodeID == w.SecretID || w.CreatedAt.IsZero() || w.VerifiedAt != nil || w.PrevSecretID != "" {
		t.Fatalf("webhook = %+v, want pending with a secret id and a code id", w)
	}
	again, _ := s.ByViewID(site.ViewID)
	if got := again.Meta.Forms[0].Webhook; got == nil || got.SecretID != w.SecretID || got.CodeID != w.CodeID {
		t.Errorf("not persisted: %+v", got)
	}
	// Only the URL and the ids come from the caller.
	forged := NewFormWebhook(hookURL)
	forged.Status = WebhookActive
	if g, err := s.AddForm(site, Form{Name: "B", Recipient: "a@example.com", Webhook: forged}, 10); err != nil || g.Webhook.Status != WebhookPending {
		t.Errorf("an added webhook = %+v, %v; want pending", g.Webhook, err)
	}
}

func TestFormWithoutWebhookWritesNoField(t *testing.T) {
	s, site := formSite(t)
	addForm(t, s, site, "Contact", "a@example.com")
	raw, err := os.ReadFile(filepath.Join(site.dir, "meta.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), "webhook") {
		t.Errorf("meta.json names a webhook nobody set: %s", raw)
	}
}

func TestUpdateFormWebhook(t *testing.T) {
	s, site := formSite(t)
	f := verified(t, s, site, hookedForm(t, s, site))
	if f.Webhook.Status != WebhookActive || f.Webhook.VerifiedAt == nil {
		t.Fatalf("verified webhook = %+v", f.Webhook)
	}
	// The URL it already has changes nothing, whatever secret id comes along.
	name := "Kontakt"
	g, _, err := s.UpdateForm(site, f.Key, FormPatch{Name: &name, Webhook: NewFormWebhook(hookURL)})
	if err != nil || g.Name != name || g.Webhook.SecretID != f.Webhook.SecretID || g.Webhook.Status != WebhookActive {
		t.Fatalf("same URL = %+v, %v; want the webhook as it was", g.Webhook, err)
	}
	// So does a change that does not name the webhook.
	if g, _, _ = s.UpdateForm(site, f.Key, FormPatch{Name: &name}); g.Webhook == nil || g.Webhook.Status != WebhookActive {
		t.Errorf("another field's change = %+v", g.Webhook)
	}
	// Another URL is another endpoint: it starts over with another secret.
	next := NewFormWebhook("https://other.example.com/")
	if g, _, err = s.UpdateForm(site, f.Key, FormPatch{Webhook: next}); err != nil || g.Webhook.Status != WebhookPending || g.Webhook.SecretID != next.SecretID || g.Webhook.SecretID == f.Webhook.SecretID || g.Webhook.CodeID == f.Webhook.CodeID || g.Webhook.VerifiedAt != nil {
		t.Fatalf("new URL = %+v, %v", g.Webhook, err)
	}
	if g.Status != f.Status || g.Seq != f.Seq {
		t.Error("a webhook change touched the recipient's consent")
	}
	// "" removes it, once and again.
	for range 2 {
		if g, _, err = s.UpdateForm(site, f.Key, FormPatch{Webhook: &FormWebhook{}}); err != nil || g.Webhook != nil {
			t.Fatalf("removed = %+v, %v", g.Webhook, err)
		}
	}
}

func TestVerifyFormWebhookIsForWhatWasShown(t *testing.T) {
	s, site := formSite(t)
	f := hookedForm(t, s, site)
	if _, err := s.VerifyFormWebhook(site, f.Key, "https://other.example.com/", f.Webhook.CodeID); !errors.Is(err, ErrWebhookStale) {
		t.Errorf("another URL: %v, want ErrWebhookStale", err)
	}
	if _, err := s.VerifyFormWebhook(site, f.Key, hookURL, "another"); !errors.Is(err, ErrWebhookStale) {
		t.Errorf("another code: %v, want ErrWebhookStale", err)
	}
	if _, err := s.VerifyFormWebhook(site, "nosuchkey", hookURL, f.Webhook.CodeID); !errors.Is(err, ErrFormNotFound) {
		t.Errorf("unknown form: %v", err)
	}
	g := verified(t, s, site, f)
	if again := verified(t, s, site, f); !again.Webhook.VerifiedAt.Equal(*g.Webhook.VerifiedAt) {
		t.Error("verifying twice moved the date")
	}
	bare := addForm(t, s, site, "B", "a@example.com")
	if _, err := s.VerifyFormWebhook(site, bare.Key, hookURL, "x"); !errors.Is(err, ErrNoWebhook) {
		t.Errorf("no webhook: %v, want ErrNoWebhook", err)
	}
}

func TestRotateFormWebhookSecret(t *testing.T) {
	s, site := formSite(t)
	f := hookedForm(t, s, site)
	if _, err := s.RotateFormWebhookSecret(site, f.Key, f.Webhook.SecretID); !errors.Is(err, ErrWebhookNotActive) {
		t.Errorf("rotating before the code: %v, want ErrWebhookNotActive", err)
	}
	f = verified(t, s, site, f)
	now := time.Now()
	if got := f.Webhook.SecretIDs(now); !slices.Equal(got, []string{f.Webhook.SecretID}) {
		t.Errorf("secret ids before a rotation = %v", got)
	}
	g, err := s.RotateFormWebhookSecret(site, f.Key, f.Webhook.SecretID)
	if err != nil || g.Webhook.SecretID == f.Webhook.SecretID || g.Webhook.PrevSecretID != f.Webhook.SecretID || g.Webhook.Status != WebhookActive {
		t.Fatalf("rotated = %+v, %v", g.Webhook, err)
	}
	if got := g.Webhook.SecretIDs(now); !slices.Equal(got, []string{g.Webhook.SecretID, f.Webhook.SecretID}) {
		t.Errorf("secret ids during the change-over = %v, want both", got)
	}
	if got := g.Webhook.SecretIDs(now.Add(WebhookOldSecretFor + time.Minute)); !slices.Equal(got, []string{g.Webhook.SecretID}) {
		t.Errorf("secret ids after it = %v, want the new one alone", got)
	}
	// A request that saw the secret before the change must not make another.
	if _, err := s.RotateFormWebhookSecret(site, f.Key, f.Webhook.SecretID); !errors.Is(err, ErrWebhookStale) {
		t.Errorf("rotating a secret that is gone: %v, want ErrWebhookStale", err)
	}
	h, _ := s.RotateFormWebhookSecret(site, f.Key, g.Webhook.SecretID)
	if h.Webhook.PrevSecretID != g.Webhook.SecretID {
		t.Error("a second rotation keeps the oldest secret instead of the last")
	}
}

func TestStoppedFormWebhook(t *testing.T) {
	s, site := formSite(t)
	f := verified(t, s, site, hookedForm(t, s, site))
	if _, changed, err := s.StopFormWebhook(site, f.Key, "https://other.example.com/"); err != nil || changed {
		t.Errorf("a stop for a former URL: changed=%v err=%v", changed, err)
	}
	g, changed, err := s.StopFormWebhook(site, f.Key, hookURL)
	if err != nil || !changed || g.Webhook.Status != WebhookStopped || g.Webhook.StoppedBy != WebhookStoppedByEndpoint || g.Webhook.StoppedAt == nil {
		t.Fatalf("stopped = %+v changed=%v %v", g.Webhook, changed, err)
	}
	if _, changed, _ = s.StopFormWebhook(site, f.Key, hookURL); changed {
		t.Error("stopping twice reported a change")
	}
	// No code from before the stop starts it again, neither now nor once a new
	// one was asked for.
	stale := func(when string) {
		t.Helper()
		if _, err := s.VerifyFormWebhook(site, f.Key, hookURL, f.Webhook.CodeID); !errors.Is(err, ErrWebhookStale) {
			t.Errorf("the first code %s: %v, want ErrWebhookStale", when, err)
		}
	}
	stale("while it is stopped")
	if _, err := s.RequestFormWebhookCode(site, f.Key, f.Webhook.CodeID); !errors.Is(err, ErrWebhookStale) {
		t.Errorf("a new code for the webhook before the stop: %v, want ErrWebhookStale", err)
	}
	h, err := s.RequestFormWebhookCode(site, f.Key, g.Webhook.CodeID)
	if err != nil || h.Webhook.Status != WebhookPending || h.Webhook.SecretID != f.Webhook.SecretID || h.Webhook.CodeID == f.Webhook.CodeID {
		t.Fatalf("asked again = %+v, %v; want pending with the secret it had and another code", h.Webhook, err)
	}
	stale("after a new one was asked for")
	k := verified(t, s, site, h)
	if k.Webhook.Status != WebhookActive || k.Webhook.StoppedAt != nil || k.Webhook.StoppedBy != "" {
		t.Errorf("verified again = %+v", k.Webhook)
	}
	if _, err := s.RequestFormWebhookCode(site, f.Key, k.Webhook.CodeID); !errors.Is(err, ErrWebhookActive) {
		t.Errorf("a code for a verified webhook: %v, want ErrWebhookActive", err)
	}
}

// The endpoint belongs to the old owner, and its URL often holds an access
// token: a site that changes hands takes its forms along, not their webhooks.
func TestTransferRemovesFormWebhooks(t *testing.T) {
	s, site := ownedFormSite(t)
	verified(t, s, site, hookedForm(t, s, site))
	addForm(t, s, site, "B", "b@example.com")
	if _, err := s.TransferOwner(site, "acct-1", "acct-2", nil, nil); err != nil {
		t.Fatal(err)
	}
	again, _ := s.ByViewID(site.ViewID)
	if len(again.Meta.Forms) != 2 || again.Meta.Forms[0].Webhook != nil || again.Meta.Forms[1].Webhook != nil {
		t.Fatalf("forms after a transfer = %+v, want both without a webhook", again.Meta.Forms)
	}
	raw, err := os.ReadFile(filepath.Join(site.dir, "meta.json"))
	if err != nil || strings.Contains(string(raw), "hooks.example.com") {
		t.Errorf("meta.json still names the endpoint (%v): %s", err, raw)
	}
}

// A drop has no owner; whoever set its webhook is not the account that adopts
// it.
func TestAdoptionRemovesFormWebhooks(t *testing.T) {
	s, site := formSite(t)
	verified(t, s, site, hookedForm(t, s, site))
	if err := s.AdoptOwner(site, "acct-9", nil); err != nil {
		t.Fatal(err)
	}
	again, _ := s.ByViewID(site.ViewID)
	if again.Meta.OwnerAccountID != "acct-9" || len(again.Meta.Forms) != 1 || again.Meta.Forms[0].Webhook != nil {
		t.Fatalf("adopted by %q with forms %+v, want the form without its webhook", again.Meta.OwnerAccountID, again.Meta.Forms)
	}
}

func TestRefusedMoveKeepsFormWebhooks(t *testing.T) {
	s, site := ownedFormSite(t)
	verified(t, s, site, hookedForm(t, s, site))
	if _, err := s.TransferOwner(site, "acct-9", "acct-2", nil, nil); !errors.Is(err, ErrNotOwner) {
		t.Errorf("a transfer by somebody else: %v, want ErrNotOwner", err)
	}
	if err := s.AdoptOwner(site, "acct-9", nil); !errors.Is(err, ErrNotAdoptable) {
		t.Errorf("adopting an owned site: %v, want ErrNotAdoptable", err)
	}
	again, _ := s.ByViewID(site.ViewID)
	if w := again.Meta.Forms[0].Webhook; w == nil || w.Status != WebhookActive || w.URL != hookURL {
		t.Errorf("webhook after two refused moves = %+v, want it as it was", w)
	}
}
