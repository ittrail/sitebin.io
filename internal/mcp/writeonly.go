package mcp

import (
	"errors"
	"path"
	"strings"
)

// A connection that may write and not read.
//
// sitebin:sites:write lets an agent publish and change sites; looking at them
// is sitebin:sites:read, and a person who approved only the first was told
// the agent cannot look. Every write tool answers with the site as it is
// afterwards, though, so its result has to be cut down for such a connection.
//
// The rule: it gets the outcome of its own call and what it sent itself, and
// the addresses the outcome is used at. Everything else about the site is
// left out — its settings, files, domains, forms — and a note in warnings
// says so, because the result keeps its shape: a client validates it against
// the output schema it cached, in which mode, files and the rest are
// required, so a field left out reads as empty.
//
// It is applied once, in addTool, to whatever a write tool returns. A result
// type that does not say how it is cut down cannot be registered on a write
// tool, and arguments forWriter does not know add nothing to the result, so
// what a new tool forgets is hidden rather than shown.

// CanRead reports whether the caller may see what a site holds. Only an OAuth
// access token can lack that: an account API token, an edit password and the
// community build carry no scopes and are unrestricted.
func (a Auth) CanRead() bool { return Allows(a.Scopes, a.OAuth, ScopeRead) }

// writerResult is a result a write tool may return: forWriter is what of it
// the call with the arguments in brought about or sent.
type writerResult interface{ forWriter(in any) any }

// withheldNote is the first warning of a result that was cut down.
const withheldNote = "this connection may change sites but not read them, so this result holds only what this call did. " +
	"Everything else about the site is left out: an empty or false field here does not mean the site has none. " +
	"To see the site, reconnect and approve " + ScopeRead + "."

// DetailError is a refusal that names something of the site beyond what the
// call named — another of its domains, the ports of its app. Brief is the
// same refusal without it, for a connection that may not read the site.
type DetailError struct{ Msg, Brief string }

func (e *DetailError) Error() string { return e.Msg }

// refusalForWriter is err as a connection that may not read is told it.
func refusalForWriter(err error) error {
	var d *DetailError
	if errors.As(err, &d) {
		return errors.New(d.Brief)
	}
	return err
}

func (r *SiteResult) forWriter(in any) any {
	if r == nil {
		return r
	}
	if _, ok := in.(createArgs); ok {
		// Everything in it is the caller's, and the edit password it carries
		// opens the site for reading anyway.
		return r
	}
	out := &SiteResult{
		ID: r.ID, EditID: r.EditID, ViewURL: r.ViewURL, EditURL: r.EditURL,
		Files:    []FileInfo{},
		Warnings: append([]string{withheldNote}, r.Own.Warnings...),
	}
	switch a := in.(type) {
	case updateArgs:
		out.echoSettings(a.Settings, r)
	case writeArgs:
		sent := make(map[string]bool, len(a.Files))
		for _, f := range a.Files {
			sent[path.Clean(f.Path)] = true
		}
		for _, f := range r.Files {
			if sent[f.Path] {
				out.Files = append(out.Files, f)
				out.Bytes += f.Bytes
				out.FileCount++
			}
		}
	case addDomainArgs:
		for _, d := range r.CustomDomains {
			if d == r.Own.Domain {
				out.CustomDomains = append(out.CustomDomains, d)
			}
		}
		for _, p := range r.PendingDomains {
			if p.Domain == r.Own.Domain {
				out.PendingDomains = append(out.PendingDomains, p)
			}
		}
		if a.Target != "" { // the default would name a port of the app
			out.DomainTargets = r.ownTargets()
		}
	case domainTargetArgs:
		out.DomainTargets = r.ownTargets()
	case redirectArgs:
		for _, d := range r.DomainRedirects {
			if d.Domain == r.Own.Domain {
				out.DomainRedirects = append(out.DomainRedirects, d)
			}
		}
	case viewAddressArgs:
		port := strings.TrimSpace(a.Endpoint)
		if port == "" {
			out.ViewAddress = r.ViewAddress
		}
		for _, ad := range r.Addresses {
			if port != "" && ad.Endpoint == port {
				out.Addresses = append(out.Addresses, ad)
			}
		}
	}
	return out
}

// echoSettings copies onto out, from the site as it is now, the settings the
// call sent.
func (out *SiteResult) echoSettings(sent Settings, now *SiteResult) {
	if sent.Name != nil {
		out.Name = now.Name
	}
	if sent.Tags != nil {
		out.Tags = now.Tags
	}
	if sent.Mode != nil {
		out.Mode = now.Mode
	}
	// The File viewer opens a site's only file when the one named is not
	// there: the name of that file is not the caller's.
	if sent.EntryFile != nil && *sent.EntryFile != "" && path.Clean(*sent.EntryFile) == now.EntryFile {
		out.EntryFile = now.EntryFile
	}
	if sent.ViewPassword != nil {
		out.ViewProtected = now.ViewProtected
	}
	if sent.WebDAV != nil {
		out.WebDAVEnabled = now.WebDAVEnabled
	}
	if sent.FTP != nil {
		out.FTPEnabled = now.FTPEnabled
	}
	if sent.SPA != nil {
		out.SPAFallback = now.SPAFallback
	}
	if sent.Cache != nil {
		out.Cache = now.Cache
	}
	if sent.CacheRules != nil {
		out.CacheRules = now.CacheRules
	}
	if sent.NotFoundPage != nil {
		out.NotFoundPage = now.NotFoundPage
	}
	if sent.ExpiresAt != nil {
		out.ExpiresAt = now.ExpiresAt
	}
}

// ownTargets is the port of the domain this call acted on.
func (r *SiteResult) ownTargets() []DomainTarget {
	var out []DomainTarget
	for _, t := range r.DomainTargets {
		if t.Domain == r.Own.Domain {
			out = append(out, t)
		}
	}
	return out
}

func (r *FormsResult) forWriter(in any) any {
	if r == nil {
		return r
	}
	out := &FormsResult{
		Enabled:  r.Enabled,
		Forms:    []FormResult{},
		Warnings: append([]string{withheldNote}, r.Own.Warnings...),
	}
	for _, f := range r.Forms {
		switch a := in.(type) {
		case formArgs:
			if f.Key == r.Own.Form { // the caller's from end to end
				out.Forms = append(out.Forms, f)
			}
		case formUpdateArgs:
			if f.Key == a.Key {
				out.Forms = append(out.Forms, f.echo(a.Form))
			}
		case formKeyArgs:
			if f.Key == a.Key {
				out.Forms = append(out.Forms, f.echo(FormInput{}))
			}
		case formWebhookArgs:
			if f.Key == a.Key {
				out.Forms = append(out.Forms, f.hooked(a.Action))
			}
		}
	}
	if a, ok := in.(formWebhookArgs); ok && a.Action == WebhookTest {
		out.WebhookTest = r.WebhookTest
	}
	return out
}

// echo is the form as far as a call that sent the settings in knows it: those
// settings, its key and its status, which the call may have changed.
func (f FormResult) echo(sent FormInput) FormResult {
	out := FormResult{Key: f.Key, Status: f.Status}
	if sent.Name != nil {
		out.Name = f.Name
	}
	if sent.Recipient != nil {
		out.Recipient = f.Recipient
	}
	if sent.Captcha != nil {
		out.Captcha = f.Captcha
	}
	if sent.Files != nil {
		out.Files = f.Files
	}
	if sent.Redirect != nil {
		out.Redirect = f.Redirect
	}
	// Either switch changes the HTML the page needs, which is then this
	// call's outcome. The snippet shows the other switch too, as the page
	// that carries it shows every visitor.
	if sent.Captcha != nil || sent.Files != nil {
		out.Snippet = f.Snippet
	}
	// The address is the one sent, and a secret is in a result only when this
	// call drew it. When the webhook was made, verified or last delivered to
	// may be from before: the form may have had this address already.
	if w := f.Webhook; w != nil && sent.WebhookURL != nil {
		out.Webhook = &FormWebhookResult{URL: w.URL, Status: w.Status, Secret: w.Secret}
	}
	return out
}

// hooked is the form as far as a call that worked with its webhook knows it:
// the state the call left the webhook in, and with new_secret the secret it
// drew, which nobody could read anywhere else. The address is not the
// caller's, who named only the form; it often holds an access token.
func (f FormResult) hooked(action string) FormResult {
	out := FormResult{Key: f.Key}
	if w := f.Webhook; w != nil {
		out.Webhook = &FormWebhookResult{Status: w.Status}
		if action == WebhookNewSecret {
			out.Webhook.Secret, out.Webhook.OldSecretUntil = w.Secret, w.OldSecretUntil
		}
	}
	return out
}

// An upload's result names nothing of the site but its addresses. What its
// token may do for a connection that cannot read is OpenUpload's to decide.
func (r *UploadResult) forWriter(any) any { return r }

func (r *deleteResult) forWriter(any) any { return r }
