package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/forms"
	"github.com/ittrail/sitebin.io/internal/ids"
	"github.com/ittrail/sitebin.io/internal/store"
)

// A form's webhook: besides the mail, each submission is posted to an https
// URL. internal/forms signs and delivers; this file decides who may point a
// form where, and proves that the endpoint agrees.

const (
	// Verification requests are the only ones an endpoint gets without having
	// agreed, so they are throttled like confirmation mails: per site, per
	// caller, per target host and across the instance.
	webhookCodesPerSitePerDay   = 20
	webhookCodesPerCallerPerDay = 20
	webhookCodesPerHostPerDay   = 50
	webhookCodesInstancePerDay  = 500
	webhookTriesPerHour         = 10 // codes typed in, per form
	webhookTestsPerHour         = 10 // per form
)

// formHooks is the webhook half of formsState.
type formHooks struct {
	enabled bool // SITEBIN_FORMS_WEBHOOKS
	post    forms.WebhookPoster
	queue   *forms.WebhookQueue
	keys    forms.WebhookKeys

	codeSite, codeCaller, codeHost, codeInstance *auth.Limiter
	tries, tests                                 *auth.Limiter
}

func (a *API) newFormHooks(secret []byte, post forms.WebhookPoster) *formHooks {
	perDay := func(n int) *auth.Limiter { return auth.NewLimiter(float64(n)/24, n) }
	return &formHooks{
		enabled:      a.cfg.FormsWebhooks,
		post:         post,
		queue:        forms.NewWebhookQueue(post, a.webhookTarget, a.webhookGone, a.log),
		keys:         forms.NewWebhookKeys(secret),
		codeSite:     perDay(webhookCodesPerSitePerDay),
		codeCaller:   perDay(webhookCodesPerCallerPerDay),
		codeHost:     perDay(webhookCodesPerHostPerDay),
		codeInstance: perDay(webhookCodesInstancePerDay),
		tries:        auth.NewLimiter(webhookTriesPerHour, webhookTriesPerHour),
		tests:        auth.NewLimiter(webhookTestsPerHour, webhookTestsPerHour),
	}
}

// CloseFormWebhooks ends the deliveries at shutdown: what waits for another
// attempt gets it now, and the rest is lost after at most wait.
func (a *API) CloseFormWebhooks(wait time.Duration) {
	if a.forms != nil {
		a.forms.hooks.queue.Close(wait)
	}
}

var (
	errWebhooksOff      = &apiError{409, "webhooks are switched off on this instance"}
	errWebhookThrottled = &apiError{429, "too many webhook verification requests today — try again tomorrow"}
	errWebhookStopped   = &apiError{409, "this form's webhook was stopped; send a new verification code first"}
	errWebhookTries     = &apiError{429, "too many codes were tried — try again in an hour"}
	errWebhookTests     = &apiError{429, "too many tests were sent — try again in an hour"}
	errWebhookCode      = &apiError{400, "that is not the code this form's webhook received last"}
	errWebhookOwnApp    = &apiError{400, "the webhook must not be this instance's own address"}
)

type webhookJSON struct {
	URL            string        `json:"url"`
	Status         string        `json:"status"` // pending | active | stopped | disabled
	StoppedBy      string        `json:"stopped_by,omitempty"`
	CreatedAt      time.Time     `json:"created_at"`
	VerifiedAt     *time.Time    `json:"verified_at,omitempty"`
	StoppedAt      *time.Time    `json:"stopped_at,omitempty"`
	OldSecretUntil *time.Time    `json:"old_secret_until,omitempty"`
	Delivery       *deliveryJSON `json:"delivery,omitempty"`
	// Secret is set in the one answer that made it, never in a listing.
	Secret string `json:"secret,omitempty"`
}

// deliveryJSON is how the last deliveries went, as far as this process knows:
// it is kept in memory and starts afresh with it.
type deliveryJSON struct {
	LastSuccessAt *time.Time `json:"last_success_at,omitempty"`
	LastFailureAt *time.Time `json:"last_failure_at,omitempty"`
	LastError     string     `json:"last_error,omitempty"`
	FailedInARow  int        `json:"failed_in_a_row"`
}

// webhookTestJSON is what became of a test.
type webhookTestJSON struct {
	Delivered  bool   `json:"delivered"`
	HTTPStatus int    `json:"http_status,omitempty"`
	Error      string `json:"error,omitempty"`
}

func (a *API) webhooksOn() bool { return a.forms != nil && a.forms.hooks.enabled }

// webhookListing is w as the API, MCP and the edit page see it.
func (a *API) webhookListing(site *store.Site, key string, w *store.FormWebhook) *webhookJSON {
	if w == nil {
		return nil
	}
	out := &webhookJSON{URL: w.URL, Status: w.Status, CreatedAt: w.CreatedAt, VerifiedAt: w.VerifiedAt}
	if w.Status == store.WebhookStopped {
		out.StoppedBy, out.StoppedAt = w.StoppedBy, w.StoppedAt
	}
	if now := time.Now(); len(w.SecretIDs(now)) > 1 {
		until := w.RotatedAt.Add(store.WebhookOldSecretFor)
		out.OldSecretUntil = &until
	}
	if !a.webhooksOn() {
		out.Status = "disabled"
		return out
	}
	if h, ok := a.forms.hooks.queue.Health(site.ViewID, key, w.URL); ok {
		d := &deliveryJSON{LastError: h.Reason, FailedInARow: h.FailedInARow}
		if !h.LastSuccess.IsZero() {
			t := h.LastSuccess.UTC()
			d.LastSuccessAt = &t
		}
		if !h.LastFailure.IsZero() {
			t := h.LastFailure.UTC()
			d.LastFailureAt = &t
		}
		out.Delivery = d
	}
	return out
}

// cleanWebhookURL validates what an owner entered. "" removes the webhook,
// which works with webhooks switched off too.
func (a *API) cleanWebhookURL(s string) (*store.FormWebhook, error) {
	if strings.TrimSpace(s) == "" {
		return &store.FormWebhook{}, nil
	}
	if !a.webhooksOn() {
		return nil, errWebhooksOff
	}
	u, err := forms.CleanWebhookURL(s)
	if err != nil {
		return nil, &apiError{400, err.Error()}
	}
	if webhookHost(u) == strings.ToLower(a.cfg.BaseDomain) {
		return nil, errWebhookOwnApp
	}
	return store.NewFormWebhook(u), nil
}

func webhookHost(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return p.Hostname()
}

// allowWebhookCode spends one verification request from every throttle that
// covers it.
func (a *API) allowWebhookCode(site *store.Site, u, caller string) bool {
	h := a.forms.hooks
	return h.codeSite.Allow(site.ViewID) && h.codeCaller.Allow(clientNet(caller)) && h.codeHost.Allow(webhookHost(u)) && h.codeInstance.Allow("all")
}

// asksWebhook reports whether setting want on a form with webhook cur counts
// as a verification request. The address the form has already is not asked
// again and costs nothing, except for a caller that may not see it: to that
// one the difference would confirm a guess.
func asksWebhook(cur, want *store.FormWebhook, by formCaller) bool {
	return want != nil && want.URL != "" && (by.writeOnly || cur == nil || cur.URL != want.URL)
}

func newWebhookEventID() string { return "evt_" + ids.New() }

func (a *API) webhookSource(site *store.Site, f store.Form) forms.WebhookSource {
	return forms.WebhookSource{FormName: f.Name, FormKey: f.Key, SiteID: site.ViewID, Host: a.formHost(site)}
}

// webhookSecrets are the secrets a request of f's webhook is signed with now.
func (a *API) webhookSecrets(viewID string, f store.Form) []string {
	var out []string
	for _, id := range f.Webhook.SecretIDs(time.Now()) {
		out = append(out, a.forms.hooks.keys.Secret(viewID, f.Key, id))
	}
	return out
}

// postWebhookCode posts f's webhook its verification code. reason is "" when
// the endpoint took it. A 410 Gone stops the webhook here as it does for a
// submission, and with it the code that was just sent.
func (a *API) postWebhookCode(ctx context.Context, site *store.Site, f store.Form) (reason string) {
	id, w := newWebhookEventID(), f.Webhook
	report := a.cfg.AbuseReportURL
	if report == "" {
		report = a.cfg.AbuseContact
	}
	body, err := forms.VerificationJSON(a.webhookSource(site, f), id, a.forms.hooks.keys.Code(site.ViewID, f.Key, w.CodeID, w.URL), report, time.Now())
	if err != nil {
		a.log.Error("form webhook request not built", "id", site.ViewID, "form", f.Key, "err", err)
		return "internal error"
	}
	res := a.forms.hooks.post.Post(ctx, forms.WebhookRequest{URL: w.URL, Event: forms.WebhookVerification, ID: id, Secrets: a.webhookSecrets(site.ViewID, f), Body: body})
	a.log.Info("form webhook asked for its code", "id", site.ViewID, "form", f.Key, "event", id, "status", res.Status, "reason", res.Reason)
	if res.Status == http.StatusGone {
		a.webhookGone(forms.WebhookEvent{ID: id, SiteID: site.ViewID, FormKey: f.Key, URL: w.URL})
	}
	a.refreshWebhook(site, f)
	return res.Reason
}

// refreshWebhook brings site's copy of f's webhook up to date after a request
// to it, which may take seconds: its endpoint may have stopped it, by this
// answer or by the one to a submission. Only the webhook the request went to
// is taken over, and nothing else is read again: the site may have a new
// owner by now, whose settings this caller must not see.
func (a *API) refreshWebhook(site *store.Site, f store.Form) {
	now, err := a.st.ByViewID(site.ViewID)
	if err != nil {
		return // the answer shows the webhook as it was
	}
	g, _, _ := store.FindForm(now.Meta, f.Key)
	_, i, ok := store.FindForm(site.Meta, f.Key)
	if ok && g.Webhook != nil && g.Webhook.URL == f.Webhook.URL && g.Webhook.CreatedAt.Equal(f.Webhook.CreatedAt) {
		site.Meta.Forms[i].Webhook = g.Webhook
	}
}

// webhookWritten finishes a form write that asked for want, on a form whose
// webhook was had: out says for the site's activity what became of it. The
// answer shows a new webhook's secret, and the endpoint gets its code. A code
// that does not arrive is a warning; the owner can send another.
func (a *API) webhookWritten(ctx context.Context, site *store.Site, f store.Form, had, want *store.FormWebhook, out *formsJSON) {
	if want == nil {
		return
	}
	if want.URL == "" {
		if had != nil {
			a.log.Info("form webhook removed", "id", site.ViewID, "form", f.Key)
			out.webhookDid = webhookDetail(f.Key, "remove")
		}
		return
	}
	if f.Webhook == nil || f.Webhook.SecretID != want.SecretID { // the URL it had already
		return
	}
	did := "set"
	if had != nil {
		did = "change"
	}
	a.log.Info("form webhook set", "id", site.ViewID, "form", f.Key)
	out.webhookDid = webhookDetail(f.Key, did)
	if reason := a.postWebhookCode(ctx, site, f); reason != "" {
		out.Warnings = append(out.Warnings, "the verification code did not reach the webhook ("+reason+"); send it again once the endpoint is ready")
		out.Forms = a.formsListing(site).Forms // it may have stopped the webhook
	}
	a.showWebhookSecret(site, f, out)
}

func (a *API) showWebhookSecret(site *store.Site, f store.Form, out *formsJSON) {
	for i := range out.Forms {
		if out.Forms[i].Key == f.Key && out.Forms[i].Webhook != nil {
			out.Forms[i].Webhook.Secret = a.forms.hooks.keys.Secret(site.ViewID, f.Key, f.Webhook.SecretID)
		}
	}
}

// hookedForm is the form with key, when its webhook can be worked with.
func (a *API) hookedForm(site *store.Site, key string) (store.Form, error) {
	if a.forms == nil {
		return store.Form{}, errFormsOff
	}
	if !a.forms.hooks.enabled {
		return store.Form{}, errWebhooksOff
	}
	f, _, ok := store.FindForm(site.Meta, key)
	switch {
	case !ok:
		return f, store.ErrFormNotFound
	case f.Webhook == nil:
		return f, store.ErrNoWebhook
	}
	return f, nil
}

// sendWebhookCode posts the verification code again, and lets a stopped
// webhook wait for one. A code that does not arrive is an error: sending it is
// the whole request.
func (a *API) sendWebhookCode(ctx context.Context, site *store.Site, key string, by formCaller) (formsJSON, error) {
	f, err := a.hookedForm(site, key)
	if err != nil {
		return formsJSON{}, err
	}
	if f.Webhook.Status == store.WebhookActive {
		return formsJSON{}, store.ErrWebhookActive
	}
	if !a.allowWebhookCode(site, f.Webhook.URL, by.ip) {
		return formsJSON{}, errWebhookThrottled
	}
	if f, err = a.st.RequestFormWebhookCode(site, key, f.Webhook.CodeID); err != nil {
		return formsJSON{}, err
	}
	if reason := a.postWebhookCode(ctx, site, f); reason != "" {
		return formsJSON{}, &apiError{502, "the verification code did not reach the webhook: " + reason}
	}
	return a.formsListing(site), nil
}

// verifyWebhook makes the webhook active when typed is the code its endpoint
// received.
func (a *API) verifyWebhook(site *store.Site, key, typed string) (formsJSON, error) {
	f, err := a.hookedForm(site, key)
	if err != nil {
		return formsJSON{}, err
	}
	w := f.Webhook
	switch w.Status {
	case store.WebhookActive:
		return formsJSON{}, store.ErrWebhookActive
	case store.WebhookStopped:
		return formsJSON{}, errWebhookStopped
	}
	if !a.forms.hooks.tries.Allow(site.ViewID + "/" + key) {
		return formsJSON{}, errWebhookTries
	}
	if !a.forms.hooks.keys.CheckCode(site.ViewID, key, w.CodeID, w.URL, typed) {
		return formsJSON{}, errWebhookCode
	}
	if _, err := a.st.VerifyFormWebhook(site, key, w.URL, w.CodeID); err != nil {
		return formsJSON{}, err
	}
	a.log.Info("form webhook verified", "id", site.ViewID, "form", key)
	return a.formsListing(site), nil
}

// rotateWebhookSecret draws a new secret and shows it. The old one keeps
// signing beside it for a day.
func (a *API) rotateWebhookSecret(site *store.Site, key string) (formsJSON, error) {
	f, err := a.hookedForm(site, key)
	if err != nil {
		return formsJSON{}, err
	}
	if f, err = a.st.RotateFormWebhookSecret(site, key, f.Webhook.SecretID); err != nil {
		return formsJSON{}, err
	}
	a.log.Info("form webhook secret changed", "id", site.ViewID, "form", key)
	out := a.formsListing(site)
	a.showWebhookSecret(site, f, &out)
	return out, nil
}

// testWebhook posts a sample submission and answers what became of it.
func (a *API) testWebhook(ctx context.Context, site *store.Site, key string) (webhookTestJSON, error) {
	f, err := a.hookedForm(site, key)
	if err != nil {
		return webhookTestJSON{}, err
	}
	if f.Webhook.Status != store.WebhookActive {
		return webhookTestJSON{}, store.ErrWebhookNotActive
	}
	if !a.forms.hooks.tests.Allow(site.ViewID + "/" + key) {
		return webhookTestJSON{}, errWebhookTests
	}
	id := newWebhookEventID()
	body, err := forms.TestJSON(a.webhookSource(site, f), id, time.Now())
	if err != nil {
		return webhookTestJSON{}, err
	}
	res := a.forms.hooks.post.Post(ctx, forms.WebhookRequest{URL: f.Webhook.URL, Event: forms.WebhookTest, ID: id, Secrets: a.webhookSecrets(site.ViewID, f), Body: body})
	a.log.Info("form webhook tested", "id", site.ViewID, "form", key, "event", id, "status", res.Status, "reason", res.Reason)
	switch {
	case res.OK():
		a.forms.hooks.queue.Succeeded(site.ViewID, key, f.Webhook.URL)
	case res.Status == http.StatusGone:
		a.webhookGone(forms.WebhookEvent{ID: id, SiteID: site.ViewID, FormKey: key, URL: f.Webhook.URL})
	}
	a.refreshWebhook(site, f)
	return webhookTestJSON{Delivered: res.OK(), HTTPStatus: res.Status, Error: res.Reason}, nil
}

// submissionHook adds to in what a form with a working webhook puts in the
// mail: the event id, and a line while deliveries fail. It reports whether
// the submission is an event once the mail is out.
func (a *API) submissionHook(site *store.Site, f store.Form, in *forms.SubmissionMail) bool {
	if !a.webhooksOn() || f.Webhook == nil || f.Webhook.Status != store.WebhookActive {
		return false
	}
	in.EventID = newWebhookEventID()
	if h, ok := a.forms.hooks.queue.Health(site.ViewID, f.Key, f.Webhook.URL); ok {
		in.WebhookNote = forms.WebhookFailureNote(h.FailedInARow, h.Reason)
	}
	return true
}

// offerSubmission hands a mailed submission to the queue, which answers at
// once whatever the endpoint does.
func (a *API) offerSubmission(site *store.Site, f store.Form, in forms.SubmissionMail) {
	body, err := forms.SubmissionJSON(in)
	if err != nil {
		a.log.Error("form webhook request not built", "id", site.ViewID, "form", f.Key, "err", err)
		return
	}
	a.forms.hooks.queue.Offer(forms.WebhookEvent{ID: in.EventID, SiteID: site.ViewID, FormKey: f.Key, URL: f.Webhook.URL, Body: body})
}

// webhookTarget is asked before every attempt at ev: may it still go out, and
// signed with what. It reads meta.json, so a removed webhook, a stop, a
// transfer, a lock or a deletion ends the attempts that are waiting.
func (a *API) webhookTarget(ev forms.WebhookEvent) (secrets []string, deliver bool, err error) {
	site, err := a.st.ByViewID(ev.SiteID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	f, _, ok := store.FindForm(site.Meta, ev.FormKey)
	if !ok || f.Webhook == nil || f.Webhook.URL != ev.URL || f.Webhook.Status != store.WebhookActive ||
		site.Meta.IsLocked() || site.Meta.Expired(time.Now()) {
		return nil, false, nil
	}
	return a.webhookSecrets(site.ViewID, f), true, nil
}

// webhookGone stops a webhook whose endpoint answered 410 Gone: the
// endpoint's way of saying what the stop link in a mail says.
func (a *API) webhookGone(ev forms.WebhookEvent) {
	site, err := a.st.ByViewID(ev.SiteID)
	if err == nil {
		_, _, err = a.st.StopFormWebhook(site, ev.FormKey, ev.URL)
	}
	if err != nil {
		a.log.Warn("form webhook not stopped after its endpoint answered 410", "id", ev.SiteID, "form", ev.FormKey, "event", ev.ID, "err", err)
		return
	}
	a.log.Info("form webhook stopped by its endpoint", "id", ev.SiteID, "form", ev.FormKey, "event", ev.ID)
}

// What a caller may do with a form's webhook: the last part of the route.
const (
	webhookActionCode   = "code"
	webhookActionVerify = "verify"
	webhookActionSecret = "secret"
	webhookActionTest   = "test"
)

func (a *API) formWebhook(w http.ResponseWriter, r *http.Request, site *store.Site) {
	key, action := r.PathValue("key"), r.PathValue("action")
	noteOf(r).detail = webhookDetail(key, action)
	var out any
	var err error
	status := 200
	switch action {
	case webhookActionCode:
		status = 202
		out, err = a.sendWebhookCode(r.Context(), site, key, a.formCallerOf(r, site))
	case webhookActionVerify:
		var in struct {
			Code string `json:"code"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<10)
		if derr := json.NewDecoder(r.Body).Decode(&in); derr != nil && !errors.Is(derr, io.EOF) {
			writeError(w, 400, `body must be a JSON object such as {"code": "ABCD-EFGH"}`)
			return
		}
		out, err = a.verifyWebhook(site, key, in.Code)
	case webhookActionSecret:
		out, err = a.rotateWebhookSecret(site, key)
	case webhookActionTest:
		out, err = a.testWebhook(r.Context(), site, key)
	default:
		writeError(w, 404, "not found")
		return
	}
	if err != nil {
		respondErr(w, err)
		return
	}
	writeJSON(w, status, out)
}

// webhookDetail is a line in the site's activity: the form, what was done
// (set, change, remove, code, verify, secret or test). Nothing of the URL: the
// activity moves with the site to a new owner, and even the host can be a
// secret.
func webhookDetail(key, action string) string { return key + " " + action }

// webhookOnly reports whether in changes nothing but the webhook. The
// activity then has the webhook's line alone.
func webhookOnly(in formInput) bool {
	in.WebhookURL = nil
	return in == formInput{}
}
