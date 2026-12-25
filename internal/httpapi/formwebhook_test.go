package httpapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http/httptest"
	"net/mail"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ittrail/sitebin.io/internal/auth"
	"github.com/ittrail/sitebin.io/internal/forms"
	"github.com/ittrail/sitebin.io/internal/mcp"
	"github.com/ittrail/sitebin.io/internal/store"
)

const (
	testHook   = "https://hooks.example.com/in/token-in-the-path"
	testSecret = "0123456789abcdef0123456789abcdef" // newEnv's
)

// hookPoster stands in for the endpoint: it records every request and gives
// the answer the test chose (204 by default).
type hookPoster struct {
	mu     sync.Mutex
	got    []forms.WebhookRequest
	status int
	block  chan struct{} // when set, an attempt waits for it
}

func (p *hookPoster) Post(ctx context.Context, r forms.WebhookRequest) forms.WebhookResult {
	p.mu.Lock()
	p.got = append(p.got, r)
	status, block := p.status, p.block
	p.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
		}
	}
	if status == 0 {
		status = 204
	}
	if status > 299 {
		return forms.WebhookResult{Status: status, Reason: fmt.Sprintf("the endpoint answered HTTP %d", status)}
	}
	return forms.WebhookResult{Status: status}
}

func (p *hookPoster) answer(status int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.status = status
}

// events are the requests of one kind, oldest first.
func (p *hookPoster) events(kind string) []forms.WebhookRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []forms.WebhookRequest
	for _, r := range p.got {
		if r.Event == kind {
			out = append(out, r)
		}
	}
	return out
}

// wait returns the n-th request of a kind once it arrived.
func (p *hookPoster) wait(t *testing.T, kind string, n int) forms.WebhookRequest {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if got := p.events(kind); len(got) >= n {
			return got[n-1]
		}
	}
	t.Fatalf("no %s request number %d arrived", kind, n)
	return forms.WebhookRequest{}
}

// code is the verification code in the last verification request.
func (p *hookPoster) code(t *testing.T) string {
	t.Helper()
	got := p.events(forms.WebhookVerification)
	if len(got) == 0 {
		t.Fatal("no verification request")
	}
	var b struct {
		Code string `json:"verification_code"`
	}
	if err := json.Unmarshal(got[len(got)-1].Body, &b); err != nil || b.Code == "" {
		t.Fatalf("verification body = %s (%v)", got[len(got)-1].Body, err)
	}
	return b.Code
}

// endpointFunc is an endpoint that does something while a request to it is
// under way.
type endpointFunc func(r forms.WebhookRequest) forms.WebhookResult

func (f endpointFunc) Post(_ context.Context, r forms.WebhookRequest) forms.WebhookResult {
	return f(r)
}

// webhookEnv is formsEnv with a recording endpoint and, like the server, one
// handler for all requests.
func webhookEnv(t *testing.T, over map[string]string) (*env, *recSender, *hookPoster) {
	t.Helper()
	e, rs := formsEnv(t, over)
	p := &hookPoster{}
	e.api.forms.hooks = e.api.newFormHooks([]byte(testSecret), p)
	e.handler = e.api.Public()
	t.Cleanup(func() { e.api.CloseFormWebhooks(5 * time.Second) })
	return e, rs, p
}

type hookResp struct {
	Webhooks bool     `json:"webhooks"`
	Warnings []string `json:"warnings"`
	Forms    []struct {
		Key     string
		Webhook *struct {
			URL       string     `json:"url"`
			Status    string     `json:"status"`
			StoppedBy string     `json:"stopped_by"`
			Secret    string     `json:"secret"`
			OldUntil  *time.Time `json:"old_secret_until"`
			Delivery  *struct {
				LastSuccessAt *time.Time `json:"last_success_at"`
				LastFailureAt *time.Time `json:"last_failure_at"`
				LastError     string     `json:"last_error"`
				FailedInARow  int        `json:"failed_in_a_row"`
			} `json:"delivery"`
		} `json:"webhook"`
	} `json:"forms"`
	Delivered  bool   `json:"delivered"`
	HTTPStatus int    `json:"http_status"`
	Error      string `json:"error"`
}

func (e *env) hookCall(t *testing.T, method, editID, pw, path string, body any) (*httptest.ResponseRecorder, hookResp) {
	t.Helper()
	w, _ := e.formsCall(t, method, editID, pw, path, body)
	var out hookResp
	json.Unmarshal(w.Body.Bytes(), &out)
	return w, out
}

// hookedSite is a site whose confirmed form has a verified webhook.
func hookedSite(t *testing.T, e *env, p *hookPoster) (editID, pw string, site *store.Site, f store.Form) {
	t.Helper()
	editID, pw, viewID := newFormSite(t, e)
	site, _ = e.st.ByViewID(viewID)
	f, err := e.st.AddForm(site, store.Form{Name: "Contact", Recipient: "office@example.com", Files: true}, 10)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = e.st.ConfirmForm(site, f.Key, f.Recipient, f.Seq); err != nil {
		t.Fatal(err)
	}
	if w, _ := e.hookCall(t, "PUT", editID, pw, "/"+f.Key, map[string]any{"webhook_url": testHook}); w.Code != 200 {
		t.Fatalf("set webhook = %d %s", w.Code, w.Body)
	}
	if w, _ := e.hookCall(t, "POST", editID, pw, "/"+f.Key+"/webhook/verify", map[string]any{"code": p.code(t)}); w.Code != 200 {
		t.Fatalf("verify = %d %s", w.Code, w.Body)
	}
	site, _ = e.st.ByViewID(viewID)
	f, _, _ = store.FindForm(site.Meta, f.Key)
	return editID, pw, site, f
}

// submissionAttachment is the submission.json of a mail.
func submissionAttachment(t *testing.T, m forms.Mail) []byte {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(m.Data))
	if err != nil {
		t.Fatal(err)
	}
	_, params, _ := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil {
			t.Fatal("the mail has no submission.json")
		}
		if part.FileName() == "submission.json" {
			b, err := io.ReadAll(base64.NewDecoder(base64.StdEncoding, part))
			if err != nil {
				t.Fatal(err)
			}
			return b
		}
	}
}

func TestFormWebhookFromSettingToDelivery(t *testing.T) {
	e, rs, p := webhookEnv(t, nil)
	id, pw, viewID := newFormSite(t, e)
	w, out := e.hookCall(t, "POST", id, pw, "", map[string]any{"name": "Contact", "recipient": "office@example.com", "webhook_url": "https://Hooks.Example.com/in/token-in-the-path"})
	if w.Code != 201 || !out.Webhooks || len(out.Forms) != 1 || out.Forms[0].Webhook == nil {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	h := out.Forms[0].Webhook
	if h.URL != testHook || h.Status != "pending" || !strings.HasPrefix(h.Secret, "whsec_") {
		t.Fatalf("webhook = %+v, want pending with its secret", h)
	}
	if h.Delivery != nil {
		t.Errorf("deliveries before the first = %+v", h.Delivery)
	}
	req := p.wait(t, forms.WebhookVerification, 1)
	if req.URL != testHook || len(req.Secrets) != 1 || req.Secrets[0] != h.Secret || !strings.HasPrefix(req.ID, "evt_") {
		t.Errorf("verification request = %+v", req)
	}
	if !strings.Contains(string(req.Body), viewID) || !strings.Contains(string(req.Body), "http://sitebin.example/report") {
		t.Errorf("the endpoint is not told who asks and where to report it: %s", req.Body)
	}

	key := out.Forms[0].Key
	site, _ := e.st.ByViewID(viewID)
	f, _, _ := store.FindForm(site.Meta, key)
	if _, err := e.st.ConfirmForm(site, key, f.Recipient, f.Seq); err != nil {
		t.Fatal(err)
	}
	// Nothing goes there before the code is typed in.
	if w := submit(t, e, viewHost(site), key, "name=Anna", nil); w.Code != 303 {
		t.Fatalf("submit = %d", w.Code)
	}
	if strings.Contains(string(submissionAttachment(t, rs.last(t))), `"id": "evt_`) {
		t.Error("an unverified webhook changes the mail")
	}
	if w, _ := e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/test", nil); w.Code != 409 {
		t.Errorf("a test before the code = %d, want 409", w.Code)
	}
	if w, _ := e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/verify", map[string]any{"code": "AAAA-AAAA"}); w.Code != 400 {
		t.Errorf("a wrong code = %d, want 400", w.Code)
	}
	w, out = e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/verify", map[string]any{"code": strings.ToLower(p.code(t))})
	if w.Code != 200 || out.Forms[0].Webhook.Status != "active" || out.Forms[0].Webhook.Secret != "" {
		t.Fatalf("verify = %d %s", w.Code, w.Body)
	}

	if w := submit(t, e, viewHost(site), key, "name=Anna&message=Gr%C3%BC%C3%9Fe+%3Cb%3E", nil); w.Code != 303 {
		t.Fatalf("submit = %d", w.Code)
	}
	ev := p.wait(t, forms.WebhookSubmission, 1)
	if len(p.events(forms.WebhookSubmission)) != 1 {
		t.Errorf("%d submissions posted, want the one after the code", len(p.events(forms.WebhookSubmission)))
	}
	if want := submissionAttachment(t, rs.last(t)); !bytes.Equal(ev.Body, want) {
		t.Errorf("webhook body:\n%s\nsubmission.json:\n%s", ev.Body, want)
	}
	if !strings.Contains(string(ev.Body), `"id": "`+ev.ID+`"`) || !strings.Contains(string(ev.Body), "Grüße <b>") {
		t.Errorf("body = %s", ev.Body)
	}
	if len(ev.Secrets) != 1 || ev.Secrets[0] != h.Secret {
		t.Error("the submission is not signed with the secret that was shown")
	}
	e.api.CloseFormWebhooks(5 * time.Second)
	if _, out = e.hookCall(t, "GET", id, pw, "", nil); out.Forms[0].Webhook.Delivery == nil || out.Forms[0].Webhook.Delivery.LastSuccessAt == nil {
		t.Errorf("the listing does not show the delivery: %+v", out.Forms[0].Webhook)
	}
}

// A dead or slow endpoint changes nothing for the visitor or the mail.
func TestSlowWebhookNeverHoldsTheVisitor(t *testing.T) {
	e, rs, p := webhookEnv(t, nil)
	_, _, site, f := hookedSite(t, e, p)
	release := make(chan struct{})
	p.mu.Lock()
	p.block = release
	p.mu.Unlock()
	if w := submit(t, e, viewHost(site), f.Key, "name=Anna", nil); w.Code != 303 || rs.count() != 1 {
		t.Fatalf("submit = %d, %d mails", w.Code, rs.count())
	}
	p.wait(t, forms.WebhookSubmission, 1) // under way, and the visitor was answered
	close(release)
}

func TestNoWebhookEventWithoutTheMail(t *testing.T) {
	e, rs, p := webhookEnv(t, nil)
	_, _, site, f := hookedSite(t, e, p)
	rs.err = errors.New("smtp down")
	if w := submit(t, e, viewHost(site), f.Key, "name=Anna", nil); w.Code != 502 {
		t.Fatalf("submit = %d, want 502", w.Code)
	}
	rs.err = nil
	if w := submit(t, e, viewHost(site), f.Key, "name=Bot&_gotcha=x", nil); w.Code != 303 {
		t.Fatalf("honeypot = %d", w.Code)
	}
	e.api.CloseFormWebhooks(5 * time.Second)
	if n := len(p.events(forms.WebhookSubmission)); n != 0 {
		t.Errorf("%d events for a mail that was not sent and a bot, want none", n)
	}
}

// The owner learns of lost deliveries from the listing and from the next
// mail; the visitor and the mail never notice.
func TestLostWebhookDeliveriesAreReported(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e, rs, p := webhookEnv(t, nil)
		id, pw, site, f := hookedSite(t, e, p)
		p.answer(500)
		for range 2 {
			if w := submit(t, e, viewHost(site), f.Key, "name=Anna", nil); w.Code != 303 {
				t.Fatalf("submit = %d", w.Code)
			}
			if strings.Contains(mailText(t, rs.last(t)), "webhook") {
				t.Errorf("a mail speaks of a failure before any delivery failed:\n%s", mailText(t, rs.last(t)))
			}
		}
		time.Sleep(time.Hour)
		if n := len(p.events(forms.WebhookSubmission)); n != 6 {
			t.Errorf("%d attempts for two messages, want 6", n)
		}
		_, out := e.hookCall(t, "GET", id, pw, "", nil)
		d := out.Forms[0].Webhook.Delivery
		if d == nil || d.FailedInARow != 2 || d.LastError != "the endpoint answered HTTP 500" || d.LastFailureAt == nil || d.LastSuccessAt != nil {
			t.Fatalf("delivery = %+v", d)
		}
		p.answer(200)
		submit(t, e, viewHost(site), f.Key, "name=Anna", nil)
		if s := mailText(t, rs.last(t)); !strings.Contains(s, "webhook did not accept the last 2 messages (the endpoint answered HTTP 500). They were delivered by email only.") {
			t.Errorf("mail = %s", s)
		}
		synctest.Wait()
		submit(t, e, viewHost(site), f.Key, "name=Anna", nil)
		if s := mailText(t, rs.last(t)); strings.Contains(s, "webhook") {
			t.Errorf("the note stays after a success: %s", s)
		}
		e.api.CloseFormWebhooks(time.Second)
	})
}

func TestWebhookTargetIsAskedAgain(t *testing.T) {
	e, _, p := webhookEnv(t, nil)
	_, _, site, f := hookedSite(t, e, p)
	ev := forms.WebhookEvent{SiteID: site.ViewID, FormKey: f.Key, URL: testHook}
	ask := func() (bool, error) {
		_, ok, err := e.api.webhookTarget(ev)
		return ok, err
	}
	if ok, err := ask(); !ok || err != nil {
		t.Fatalf("a verified webhook = %v %v", ok, err)
	}
	change := func(fn func(m *store.Meta)) func() {
		before := site.Meta
		forms := append([]store.Form(nil), before.Forms...)
		w := *forms[0].Webhook
		if err := e.st.Update(site, func(m *store.Meta) error { fn(m); return nil }); err != nil {
			t.Fatal(err)
		}
		return func() {
			forms[0].Webhook = &w
			if err := e.st.Update(site, func(m *store.Meta) error {
				m.Forms, m.Locked, m.ExpiresAt = forms, before.Locked, before.ExpiresAt
				return nil
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	past := time.Now().Add(-time.Hour)
	for name, fn := range map[string]func(m *store.Meta){
		"form deleted":    func(m *store.Meta) { m.Forms = nil },
		"webhook removed": func(m *store.Meta) { m.Forms[0].Webhook = nil },
		"another URL":     func(m *store.Meta) { m.Forms[0].Webhook.URL = "https://other.example.com/" },
		"stopped":         func(m *store.Meta) { m.Forms[0].Webhook.Status = store.WebhookStopped },
		"pending":         func(m *store.Meta) { m.Forms[0].Webhook.Status = store.WebhookPending },
		"locked":          func(m *store.Meta) { m.Locked = &store.SiteLock{At: past, Reason: "phishing", By: "operator"} },
		"expired":         func(m *store.Meta) { m.ExpiresAt = &past },
	} {
		undo := change(fn)
		if ok, err := ask(); ok || err != nil {
			t.Errorf("%s: deliver = %v, %v; want the event dropped", name, ok, err)
		}
		undo()
		if ok, _ := ask(); !ok {
			t.Fatalf("%s: could not be undone", name)
		}
	}
	// A site that cannot be read is not a site without a webhook.
	meta := filepath.Join(e.cfg.DataDir, "sites", site.ViewID, "meta.json")
	raw, err := os.ReadFile(meta)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(meta, []byte("{"), 0o644)
	if _, err := ask(); err == nil {
		t.Error("an unreadable site answered like one without a webhook")
	}
	os.WriteFile(meta, raw, 0o644)
	if err := e.st.ForceDelete(site); err != nil {
		t.Fatal(err)
	}
	if ok, err := ask(); ok || err != nil {
		t.Errorf("a deleted site: deliver = %v, %v", ok, err)
	}
}

func TestEndpointThatIsGoneStopsTheWebhook(t *testing.T) {
	e, rs, p := webhookEnv(t, nil)
	id, pw, site, f := hookedSite(t, e, p)
	first := p.code(t)
	p.answer(410)
	submit(t, e, viewHost(site), f.Key, "name=Anna", nil)
	p.wait(t, forms.WebhookSubmission, 1)
	var out hookResp
	for range 200 {
		if _, out = e.hookCall(t, "GET", id, pw, "", nil); out.Forms[0].Webhook.Status == "stopped" {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h := out.Forms[0].Webhook; h.Status != "stopped" || h.StoppedBy != "endpoint" {
		t.Fatalf("after 410 = %+v", h)
	}
	submit(t, e, viewHost(site), f.Key, "name=Anna", nil)
	if rs.count() != 2 || len(p.events(forms.WebhookSubmission)) != 1 {
		t.Errorf("%d mails, %d events; want the mail alone after the stop", rs.count(), len(p.events(forms.WebhookSubmission)))
	}
	try := func(code string) int {
		w, _ := e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/verify", map[string]any{"code": code})
		return w.Code
	}
	// An endpoint that answers 410 to the code as well stays stopped, and the
	// code it got first does not start it.
	w, _ := e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/code", nil)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "HTTP 410") {
		t.Errorf("a code for an endpoint that is gone = %d %s, want 502", w.Code, w.Body)
	}
	if _, out = e.hookCall(t, "GET", id, pw, "", nil); out.Forms[0].Webhook.Status != "stopped" || out.Forms[0].Webhook.StoppedBy != "endpoint" {
		t.Errorf("after 410 to the code = %+v, want it stopped", out.Forms[0].Webhook)
	}
	if got := try(first); got != 409 {
		t.Errorf("the very first code after 410 = %d, want 409", got)
	}
	unread := p.code(t) // sent with the request that was answered 410
	// Starting again takes a new code, not a new secret.
	p.answer(204)
	w, out = e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/code", nil)
	if w.Code != 202 || out.Forms[0].Webhook.Status != "pending" || out.Forms[0].Webhook.Secret != "" {
		t.Fatalf("code = %d %s", w.Code, w.Body)
	}
	for name, old := range map[string]string{"the very first code": first, "the code from before the last stop": unread} {
		if got := try(old); got != 400 {
			t.Errorf("%s = %d, want 400", name, got)
		}
	}
	if w, _ = e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/verify", map[string]any{"code": p.code(t)}); w.Code != 200 {
		t.Errorf("verify = %d %s", w.Code, w.Body)
	}
	if w, _ = e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/code", nil); w.Code != 409 {
		t.Errorf("a code for a verified webhook = %d, want 409", w.Code)
	}
}

// An endpoint that is gone from the start never gets past pending, and the
// owner still learns the secret of what they set.
func TestNewWebhookWhoseEndpointIsGone(t *testing.T) {
	e, _, p := webhookEnv(t, nil)
	p.answer(410)
	id, pw, _ := newFormSite(t, e)
	w, out := e.hookCall(t, "POST", id, pw, "", map[string]any{"name": "Contact", "recipient": "office@example.com", "webhook_url": testHook})
	if w.Code != 201 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "HTTP 410") {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	if h := out.Forms[0].Webhook; h.Status != "stopped" || h.StoppedBy != "endpoint" || !strings.HasPrefix(h.Secret, "whsec_") {
		t.Errorf("webhook = %+v, want stopped, with its secret", h)
	}
	if w, _ = e.hookCall(t, "POST", id, pw, "/"+out.Forms[0].Key+"/webhook/verify", map[string]any{"code": p.code(t)}); w.Code != 409 {
		t.Errorf("its code = %d, want 409", w.Code)
	}
}

func TestWebhookSecretRotation(t *testing.T) {
	e, _, p := webhookEnv(t, nil)
	id, pw, site, f := hookedSite(t, e, p)
	first := e.api.forms.hooks.keys.Secret(site.ViewID, f.Key, f.Webhook.SecretID)
	w, out := e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/secret", nil)
	if w.Code != 200 {
		t.Fatalf("secret = %d %s", w.Code, w.Body)
	}
	h := out.Forms[0].Webhook
	if !strings.HasPrefix(h.Secret, "whsec_") || h.Secret == first || h.Status != "active" || h.OldUntil == nil || time.Until(*h.OldUntil) < 23*time.Hour {
		t.Fatalf("webhook after a rotation = %+v", h)
	}
	submit(t, e, viewHost(site), f.Key, "name=Anna", nil)
	if got := p.wait(t, forms.WebhookSubmission, 1).Secrets; len(got) != 2 || got[0] != h.Secret || got[1] != first {
		t.Error("a request during the change-over is not signed with the new and the old secret")
	}
}

func TestWebhookTest(t *testing.T) {
	e, rs, p := webhookEnv(t, nil)
	id, pw, _, f := hookedSite(t, e, p)
	w, out := e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/test", nil)
	if w.Code != 200 || !out.Delivered || out.HTTPStatus != 204 || out.Error != "" {
		t.Fatalf("test = %d %s", w.Code, w.Body)
	}
	if req := p.wait(t, forms.WebhookTest, 1); !strings.Contains(string(req.Body), `"test": true`) || req.URL != testHook {
		t.Errorf("test request = %s", req.Body)
	}
	p.answer(500)
	w, out = e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/test", nil)
	if w.Code != 200 || out.Delivered || out.HTTPStatus != 500 || out.Error != "the endpoint answered HTTP 500" {
		t.Errorf("a refused test = %d %s", w.Code, w.Body)
	}
	if rs.count() != 0 {
		t.Error("a test mailed the recipient")
	}
	for range webhookTestsPerHour - 2 {
		e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/test", nil)
	}
	if w, _ = e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/test", nil); w.Code != 429 {
		t.Errorf("test %d in an hour = %d, want 429", webhookTestsPerHour+1, w.Code)
	}
	p.answer(410)
	e.api.forms.hooks.tests = auth.NewLimiter(1, 1)
	e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/test", nil)
	if _, out = e.hookCall(t, "GET", id, pw, "", nil); out.Forms[0].Webhook.Status != "stopped" {
		t.Error("410 to a test did not stop the webhook")
	}
}

func TestWebhookRefusals(t *testing.T) {
	e, _, p := webhookEnv(t, nil)
	id, pw, viewID := newFormSite(t, e)
	for _, u := range []string{"http://hooks.example.com/", "https://127.0.0.1/", "https://localhost/", "https://[::1]/", "https://hooks.example.com:22/",
		"https://u:p@hooks.example.com/", "https://sitebin.example/api/sites", "https://SITEBIN.example:8443/"} {
		w, _ := e.hookCall(t, "POST", id, pw, "", map[string]any{"name": "Contact", "recipient": "office@example.com", "webhook_url": u})
		if w.Code != 400 {
			t.Errorf("%s = %d, want 400", u, w.Code)
		}
	}
	site, _ := e.st.ByViewID(viewID)
	if len(site.Meta.Forms) != 0 || len(p.got) != 0 {
		t.Errorf("a refused webhook left %d forms and sent %d requests", len(site.Meta.Forms), len(p.got))
	}
	// A form without one answers the webhook's routes in words.
	e.hookCall(t, "POST", id, pw, "", map[string]any{"name": "Contact", "recipient": "office@example.com"})
	_, out := e.hookCall(t, "GET", id, pw, "", nil)
	key := out.Forms[0].Key
	if out.Forms[0].Webhook != nil {
		t.Error("a form without a webhook lists one")
	}
	for _, action := range []string{"code", "verify", "secret", "test"} {
		if w, _ := e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/"+action, map[string]any{"code": "x"}); w.Code != 404 || !strings.Contains(w.Body.String(), "no webhook") {
			t.Errorf("%s without a webhook = %d %s", action, w.Code, w.Body)
		}
	}
	if w, _ := e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/launch", nil); w.Code != 404 {
		t.Errorf("an unknown action = %d, want 404", w.Code)
	}
	if w, _ := e.hookCall(t, "POST", id, "wrong", "/"+key+"/webhook/test", nil); w.Code != 401 {
		t.Errorf("without the password = %d, want 401", w.Code)
	}
}

// Nobody can aim forms at a stranger's endpoint: what goes out unverified is
// counted per site, caller, target and instance, before anything is created.
func TestWebhookVerificationIsThrottled(t *testing.T) {
	e, _, p := webhookEnv(t, nil)
	id, pw, viewID := newFormSite(t, e)
	_, out := e.hookCall(t, "POST", id, pw, "", map[string]any{"name": "Contact", "recipient": "office@example.com", "webhook_url": testHook})
	key := out.Forms[0].Key
	for range webhookCodesPerSitePerDay - 1 {
		if w, _ := e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/code", nil); w.Code != 202 {
			t.Fatalf("code = %d %s", w.Code, w.Body)
		}
	}
	if w, _ := e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/code", nil); w.Code != 429 {
		t.Errorf("request %d of the day = %d, want 429", webhookCodesPerSitePerDay+1, w.Code)
	}
	if w, _ := e.hookCall(t, "PUT", id, pw, "/"+key, map[string]any{"name": "Renamed", "webhook_url": "https://other.example.com/"}); w.Code != 429 {
		t.Errorf("another URL = %d, want 429", w.Code)
	}
	if w, _ := e.hookCall(t, "POST", id, pw, "", map[string]any{"name": "B", "recipient": "b@example.com", "webhook_url": testHook}); w.Code != 429 {
		t.Errorf("another form = %d, want 429", w.Code)
	}
	site, _ := e.st.ByViewID(viewID)
	if len(site.Meta.Forms) != 1 || site.Meta.Forms[0].Name != "Contact" || site.Meta.Forms[0].Webhook.URL != testHook {
		t.Errorf("a throttled change was written: %+v", site.Meta.Forms)
	}
	if n := len(p.events(forms.WebhookVerification)); n != webhookCodesPerSitePerDay {
		t.Errorf("%d verification requests went out, want %d", n, webhookCodesPerSitePerDay)
	}
	// Naming the URL it has costs nothing.
	if w, _ := e.hookCall(t, "PUT", id, pw, "/"+key, map[string]any{"webhook_url": testHook}); w.Code != 200 {
		t.Errorf("the same URL again = %d", w.Code)
	}
	// The target is counted across sites and callers.
	h := e.api.forms.hooks
	for h.codeHost.Allow("hooks.example.com") {
	}
	id2, pw2, _ := newFormSite(t, e)
	w, _ := e.formsCallFrom(t, "203.0.113.77", "POST", id2, pw2, "", map[string]any{"name": "C", "recipient": "c@example.com", "webhook_url": "https://hooks.example.com:8443/else"})
	if w.Code != 429 {
		t.Errorf("a target over its budget = %d, want 429", w.Code)
	}
	// Guessing the code is limited too.
	for range webhookTriesPerHour {
		e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/verify", map[string]any{"code": "AAAA-AAAA"})
	}
	if w, _ := e.hookCall(t, "POST", id, pw, "/"+key+"/webhook/verify", map[string]any{"code": p.code(t)}); w.Code != 429 {
		t.Errorf("a try after the budget = %d, want 429", w.Code)
	}
}

// A code that could not be delivered is a warning on a new form, and the
// answer to a request for one.
func TestWebhookCodeNotDelivered(t *testing.T) {
	e, _, p := webhookEnv(t, nil)
	p.answer(500)
	id, pw, _ := newFormSite(t, e)
	w, out := e.hookCall(t, "POST", id, pw, "", map[string]any{"name": "Contact", "recipient": "office@example.com", "webhook_url": testHook})
	if w.Code != 201 || len(out.Warnings) != 1 || !strings.Contains(out.Warnings[0], "the endpoint answered HTTP 500") || out.Forms[0].Webhook.Secret == "" {
		t.Fatalf("add = %d %s", w.Code, w.Body)
	}
	if w, _ = e.hookCall(t, "POST", id, pw, "/"+out.Forms[0].Key+"/webhook/code", nil); w.Code != 502 || !strings.Contains(w.Body.String(), "the endpoint answered HTTP 500") {
		t.Errorf("code = %d %s, want 502 with the reason", w.Code, w.Body)
	}
}

func TestWebhooksSwitchedOff(t *testing.T) {
	e, rs, p := webhookEnv(t, map[string]string{"SITEBIN_FORMS_WEBHOOKS": "false"})
	id, pw, viewID := newFormSite(t, e)
	w, _ := e.hookCall(t, "POST", id, pw, "", map[string]any{"name": "Contact", "recipient": "office@example.com", "webhook_url": testHook})
	if w.Code != 409 || !strings.Contains(w.Body.String(), "switched off") {
		t.Fatalf("add = %d %s, want 409", w.Code, w.Body)
	}
	// One from before the switch gets nothing and can still be removed.
	site, _ := e.st.ByViewID(viewID)
	hook := store.NewFormWebhook(testHook)
	f, _ := e.st.AddForm(site, store.Form{Name: "Contact", Recipient: "office@example.com", Webhook: hook}, 10)
	e.st.VerifyFormWebhook(site, f.Key, testHook, hook.SecretID)
	e.st.ConfirmForm(site, f.Key, f.Recipient, f.Seq)
	_, out := e.hookCall(t, "GET", id, pw, "", nil)
	if out.Webhooks || out.Forms[0].Webhook.Status != "disabled" {
		t.Errorf("listing = %+v", out)
	}
	if w := submit(t, e, viewHost(site), f.Key, "name=Anna", nil); w.Code != 303 || rs.count() != 1 {
		t.Errorf("submit = %d, %d mails", w.Code, rs.count())
	}
	for _, action := range []string{"code", "verify", "secret", "test"} {
		if w, _ := e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/"+action, map[string]any{"code": "x"}); w.Code != 409 {
			t.Errorf("%s = %d, want 409", action, w.Code)
		}
	}
	e.api.CloseFormWebhooks(5 * time.Second)
	if len(p.got) != 0 {
		t.Errorf("%d requests went out with webhooks off", len(p.got))
	}
	if w, out = e.hookCall(t, "PUT", id, pw, "/"+f.Key, map[string]any{"webhook_url": ""}); w.Code != 200 || out.Forms[0].Webhook != nil {
		t.Errorf("removing = %d %s", w.Code, w.Body)
	}
}

// transferred moves a site to another account and returns its new password.
func transferred(t *testing.T, e *env, site *store.Site) (pw string) {
	t.Helper()
	fresh, err := e.st.ByViewID(site.ViewID)
	if err != nil {
		t.Fatal(err)
	}
	if err = e.st.Update(fresh, func(m *store.Meta) error { m.OwnerAccountID = "acct-1"; return nil }); err != nil {
		t.Fatal(err)
	}
	pw, err = e.st.TransferOwner(fresh, "acct-1", "acct-2", nil, func(*store.Meta, time.Time) bool { return true })
	if err != nil {
		t.Fatal(err)
	}
	return pw
}

// A webhook stays with the account that set it: the new owner sees neither
// its URL nor its secret, and sets one of their own.
func TestTransferRemovesTheWebhook(t *testing.T) {
	e, rs, p := webhookEnv(t, nil)
	_, _, site, f := hookedSite(t, e, p)
	old := e.api.forms.hooks.keys.Secret(site.ViewID, f.Key, f.Webhook.SecretID)
	pw := transferred(t, e, site)
	w, out := e.hookCall(t, "GET", site.EditID, pw, "", nil)
	if w.Code != 200 || len(out.Forms) != 1 || out.Forms[0].Webhook != nil || strings.Contains(w.Body.String(), "hooks.example.com") {
		t.Fatalf("after the transfer = %d %s", w.Code, w.Body)
	}
	if w, _ = e.hookCall(t, "POST", site.EditID, pw, "/"+f.Key+"/webhook/code", nil); w.Code != 404 {
		t.Errorf("a code for the old owner's webhook = %d, want 404", w.Code)
	}
	if w := submit(t, e, viewHost(site), f.Key, "name=Anna", nil); w.Code != 303 || rs.count() != 1 {
		t.Errorf("submit = %d, %d mails; the form goes on by mail", w.Code, rs.count())
	}
	w, out = e.hookCall(t, "PUT", site.EditID, pw, "/"+f.Key, map[string]any{"webhook_url": testHook})
	if w.Code != 200 || out.Forms[0].Webhook.Status != "pending" || !strings.HasPrefix(out.Forms[0].Webhook.Secret, "whsec_") || out.Forms[0].Webhook.Secret == old {
		t.Errorf("the new owner's own webhook = %d %s", w.Code, w.Body)
	}
	if n := len(p.events(forms.WebhookSubmission)); n != 0 {
		t.Errorf("%d submissions were posted after the transfer, want none", n)
	}
}

// A request that passed its gate before a transfer learns and changes nothing
// of the webhook the new owner has set since.
func TestStaleRequestLearnsNothingOfANewOwnersWebhook(t *testing.T) {
	for _, state := range []string{"pending", "stopped", "active"} {
		t.Run(state, func(t *testing.T) {
			e, _, p := webhookEnv(t, nil)
			_, _, site, f := hookedSite(t, e, p)
			// What the old owner's requests hold: the site as their gate read it.
			gate := func() *store.Site {
				s, err := e.st.ByViewID(site.ViewID)
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			stop := func() {
				if _, _, err := e.st.StopFormWebhook(gate(), f.Key, testHook); err != nil {
					t.Fatal(err)
				}
			}
			rotating := gate()
			stop()
			asking, setting := gate(), gate()
			if _, err := e.api.sendWebhookCode(context.Background(), gate(), f.Key, formCaller{ip: "192.0.2.1"}); err != nil {
				t.Fatal(err)
			}
			typing, code := gate(), p.code(t)

			pw := transferred(t, e, site)
			w, out := e.hookCall(t, "PUT", site.EditID, pw, "/"+f.Key, map[string]any{"webhook_url": testHook})
			if w.Code != 200 {
				t.Fatalf("the new owner's webhook = %d %s", w.Code, w.Body)
			}
			secret := out.Forms[0].Webhook.Secret
			if secret == "" {
				t.Fatal("the new owner was not shown the secret")
			}
			switch state {
			case "stopped":
				stop()
			case "active":
				if w, _ = e.hookCall(t, "POST", site.EditID, pw, "/"+f.Key+"/webhook/verify", map[string]any{"code": p.code(t)}); w.Code != 200 {
					t.Fatalf("verify = %d %s", w.Code, w.Body)
				}
			}
			stored := func() string {
				b, _ := json.Marshal(gate().Meta.Forms[0].Webhook)
				return string(b)
			}
			before := stored()

			url := testHook
			for name, do := range map[string]func() (formsJSON, error){
				"new secret": func() (formsJSON, error) { return e.api.rotateWebhookSecret(rotating, f.Key) },
				"send code": func() (formsJSON, error) {
					return e.api.sendWebhookCode(context.Background(), asking, f.Key, formCaller{ip: "192.0.2.1"})
				},
				// The next two never gave the secret away; this keeps it that way.
				"verify": func() (formsJSON, error) { return e.api.verifyWebhook(typing, f.Key, code) },
				"set": func() (formsJSON, error) {
					return e.api.updateForm(context.Background(), setting, f.Key, formInput{WebhookURL: &url}, formCaller{ip: "192.0.2.1"})
				},
			} {
				got, err := do()
				b, _ := json.Marshal(got)
				if strings.Contains(string(b), "whsec_") || strings.Contains(string(b), secret) {
					t.Errorf("%s: the old owner's request got the new owner's secret", name)
				}
				if err == nil && name != "set" { // the URL the form has already is no change
					t.Errorf("%s: a request from before the transfer was carried out", name)
				}
			}
			if after := stored(); after != before {
				t.Errorf("the new owner's webhook changed:\n%s\n%s", before, after)
			}
		})
	}
}

// A code that was right when its request passed the gate starts nothing once
// the endpoint has stopped the webhook and another code is under way.
func TestCodeTypedBeforeAStop(t *testing.T) {
	e, _, p := webhookEnv(t, nil)
	_, _, site, f := hookedSite(t, e, p)
	askAgain := func() (now *store.Site) {
		t.Helper()
		if _, _, err := e.st.StopFormWebhook(site, f.Key, testHook); err != nil {
			t.Fatal(err)
		}
		if _, err := e.api.sendWebhookCode(context.Background(), site, f.Key, formCaller{ip: "192.0.2.1"}); err != nil {
			t.Fatal(err)
		}
		now, err := e.st.ByViewID(site.ViewID)
		if err != nil {
			t.Fatal(err)
		}
		return now
	}
	typing, code := askAgain(), p.code(t)
	now := askAgain()
	if _, err := e.api.verifyWebhook(typing, f.Key, code); !errors.Is(err, store.ErrWebhookStale) {
		t.Errorf("the code from before the stop: %v, want ErrWebhookStale", err)
	}
	if _, err := e.api.verifyWebhook(now, f.Key, p.code(t)); err != nil {
		t.Errorf("the code sent last: %v", err)
	}
}

// webhookActivity is what the site's activity says of its forms: action and
// detail of each line, oldest first.
func webhookActivity(t *testing.T, e *env, viewID string) []string {
	t.Helper()
	site, err := e.st.ByViewID(viewID)
	if err != nil {
		t.Fatal(err)
	}
	es, err := e.st.Provenance(site)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, en := range es {
		if strings.HasPrefix(en.Action, "form-") {
			out = append(out, fmt.Sprintf("%s: %s", en.Action, en.Detail))
		}
	}
	return out
}

// Whoever may change a form may point it at their own endpoint, so the
// activity names every change of a webhook. It moves with the site to a new
// owner, so it names nothing of the endpoint: a host can be a secret too.
func TestWebhookChangesAreInTheActivity(t *testing.T) {
	const next = "https://hooks.example.net/in/another-token?key=1"
	type step func(name, url *string, key string) (string, error)
	run := func(t *testing.T, e *env, viewID string, add, update step) {
		name, first, second, none := "Contact", testHook, next, ""
		key, err := add(&name, &first, "")
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range []struct{ name, url *string }{
			{&name, &second}, // two changes, two lines
			{nil, &second},   // no change: a line about the form, as before
			{nil, &none},
			{nil, &none}, // nothing left to remove
			{nil, &first},
		} {
			if _, err := update(c.name, c.url, key); err != nil {
				t.Fatal(err)
			}
		}
		want := []string{
			"form-add: Contact",
			"form-webhook: " + key + " set",
			"form-update: " + key,
			"form-webhook: " + key + " change",
			"form-update: " + key,
			"form-webhook: " + key + " remove",
			"form-update: " + key,
			"form-webhook: " + key + " set",
		}
		if got := webhookActivity(t, e, viewID); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("activity:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	t.Run("api", func(t *testing.T) {
		e, _, _ := webhookEnv(t, nil)
		id, pw, viewID := newFormSite(t, e)
		call := func(method, path string, code int, body map[string]any) (string, error) {
			w, out := e.hookCall(t, method, id, pw, path, body)
			if w.Code != code || len(out.Forms) != 1 {
				return "", fmt.Errorf("%s %s = %d %s", method, path, w.Code, w.Body)
			}
			return out.Forms[0].Key, nil
		}
		run(t, e, viewID, func(name, url *string, _ string) (string, error) {
			return call("POST", "", 201, map[string]any{"name": *name, "recipient": "office@example.com", "webhook_url": *url})
		}, func(name, url *string, key string) (string, error) {
			body := map[string]any{"webhook_url": *url}
			if name != nil {
				body["name"] = *name
			}
			return call("PUT", "/"+key, 200, body)
		})
		// The same routes, for a site that never had a webhook.
		id, pw, viewID = newFormSite(t, e)
		key, err := call("POST", "", 201, map[string]any{"name": "Other", "recipient": "office@example.com"})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = call("PUT", "/"+key, 200, map[string]any{"name": "Another"}); err != nil {
			t.Fatal(err)
		}
		want := "form-add: Other\nform-update: " + key
		if got := strings.Join(webhookActivity(t, e, viewID), "\n"); got != want {
			t.Errorf("activity of the other site:\n%s\nwant:\n%s", got, want)
		}
	})
	t.Run("mcp", func(t *testing.T) {
		e, _, _ := webhookEnv(t, nil)
		id, pw, viewID := newFormSite(t, e)
		ops, auth, ref := mcpOps{e.api}, mcp.Auth{ClientIP: "192.0.2.9"}, mcp.SiteRef{EditID: id, EditPassword: pw}
		run(t, e, viewID, func(name, url *string, _ string) (string, error) {
			to := "office@example.com"
			out, err := ops.AddForm(context.Background(), auth, ref, mcp.FormInput{Name: name, Recipient: &to, WebhookURL: url})
			if err != nil {
				return "", err
			}
			return out.Forms[0].Key, nil
		}, func(name, url *string, key string) (string, error) {
			_, err := ops.UpdateForm(context.Background(), auth, ref, key, mcp.FormInput{Name: name, WebhookURL: url})
			return key, err
		})
	})
}

// Neither the secret nor the code can be read back, and nothing of a
// submission or the webhook's address reaches the log or stays in the site's
// folder, whatever happens to the webhook.
func TestWebhookLeavesNothingBehind(t *testing.T) {
	var log bytes.Buffer
	e, rs := formsEnv(t, nil)
	e.api.log = slog.New(slog.NewTextHandler(&lockedWriter{w: &log}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	p := &hookPoster{}
	e.api.forms.hooks = e.api.newFormHooks([]byte(testSecret), p)
	id, pw, site, f := hookedSite(t, e, p)
	secret := e.api.forms.hooks.keys.Secret(site.ViewID, f.Key, f.Webhook.SecretID)
	code := p.code(t)
	p.answer(500)
	e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/test", nil)
	submit(t, e, viewHost(site), f.Key, "name=Annegret&message=streng-geheim", nil)
	e.api.CloseFormWebhooks(5 * time.Second)
	if rs.count() != 1 {
		t.Fatal("no mail")
	}
	w, _ := e.hookCall(t, "GET", id, pw, "", nil)
	if s := w.Body.String(); strings.Contains(s, secret) || strings.Contains(s, code) || strings.Contains(s, f.Webhook.SecretID) || strings.Contains(s, f.Webhook.CodeID) {
		t.Errorf("the listing gives the secret away: %s", s)
	}
	// The endpoint stops it, twice, and its owner takes it off.
	p.answer(410)
	e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/test", nil)
	e.hookCall(t, "POST", id, pw, "/"+f.Key+"/webhook/code", nil)
	if w, _ := e.hookCall(t, "PUT", id, pw, "/"+f.Key, map[string]any{"webhook_url": ""}); w.Code != 200 {
		t.Fatalf("remove = %d %s", w.Code, w.Body)
	}
	for _, bad := range []string{secret, code, "hooks.example", "token-in-the-path", "Annegret", "streng-geheim"} {
		if strings.Contains(log.String(), bad) {
			t.Errorf("the log holds %q:\n%s", bad, log.String())
		}
	}
	for _, want := range []string{"form webhook not delivered", "form webhook stopped by its endpoint", "form webhook removed"} {
		if !strings.Contains(log.String(), want) {
			t.Errorf("the log does not say %q:\n%s", want, log.String())
		}
	}
	err := filepath.WalkDir(e.cfg.DataDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.Type().IsRegular() { // the indexes are links
			return err
		}
		b, err := os.ReadFile(path)
		for _, bad := range []string{secret, code, "hooks.example", "Annegret", "streng-geheim"} {
			if strings.Contains(string(b), bad) {
				t.Errorf("%s holds %q", path, bad)
			}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	prov, err := os.ReadFile(filepath.Join(e.cfg.DataDir, "sites", site.ViewID, "provenance.jsonl"))
	if err != nil || !strings.Contains(string(prov), "form-webhook") {
		t.Errorf("activity log = %s (%v), want the webhook's actions", prov, err)
	}
}

type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(b []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(b)
}
