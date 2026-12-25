package forms

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"mime"
	"mime/multipart"
	"net/mail"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestCleanWebhookURL(t *testing.T) {
	for in, want := range map[string]string{
		"https://hooks.example.com/catch/1":           "https://hooks.example.com/catch/1",
		"  https://Hooks.Example.COM/Catch?k=A%2Fb  ": "https://hooks.example.com/Catch?k=A%2Fb",
		"https://hooks.example.com":                   "https://hooks.example.com",
		"https://hooks.example.com:443/x":             "https://hooks.example.com:443/x",
		"https://hooks.example.com:8443/x":            "https://hooks.example.com:8443/x",
		"HTTPS://hooks.example.com/x":                 "https://hooks.example.com/x",
		"https://xn--bcher-kva.example/x":             "https://xn--bcher-kva.example/x",
		"https://b\u00fccher.example/x":               "https://xn--bcher-kva.example/x",
		"https://hooks.example.com./x":                "https://hooks.example.com/x",
		"https://hooks.example.com/a/b?x=1&y=2":       "https://hooks.example.com/a/b?x=1&y=2",
		"https://hooks.example.com/" + rep("a", 2000): "https://hooks.example.com/" + rep("a", 2000),
	} {
		got, err := CleanWebhookURL(in)
		if err != nil || got != want {
			t.Errorf("CleanWebhookURL(%.60q) = %.60q, %v; want %.60q", in, got, err, want)
		}
	}
	for _, in := range []string{
		"", "hooks.example.com/x", "/x", "https://", "https:///x", "https:hooks.example.com",
		"http://hooks.example.com/x", "ftp://hooks.example.com/x", "file:///etc/passwd", "javascript:alert(1)",
		"https://user:pw@hooks.example.com/x", "https://user@hooks.example.com/x",
		"https://hooks.example.com/x#part",
		"https://hooks.example.com:80/x", "https://hooks.example.com:22/", "https://hooks.example.com:0/", "https://hooks.example.com:/x",
		// no address, in any notation a resolver might read as one
		"https://127.0.0.1/x", "https://[::1]/x", "https://[::ffff:127.0.0.1]/x", "https://2130706433/x",
		"https://0x7f.0.0.1/x", "https://0x7f000001/x", "https://127.1/x", "https://10.0.0.1./x", "https://1.2.3.0x4/x",
		// no single-label name: the machine's and the containers' own
		"https://localhost/x", "https://mysql/x", "https://db./x",
		"https://hooks.example.com/a\r\nX: y", "https://hooks.example.com/a\x00", "https://hooks..example.com/", "https://-a.example.com/",
		"https://hooks_1.example com/", "https://hooks.example.com\\@evil.example/",
		"https://hooks.example.com/" + rep("a", 2100),
	} {
		if got, err := CleanWebhookURL(in); err == nil {
			t.Errorf("CleanWebhookURL(%.60q) = %.60q, want an error", in, got)
		}
	}
}

func rep(s string, n int) string { return strings.Repeat(s, n) }

func TestWebhookSecretIsBoundToItsForm(t *testing.T) {
	k := NewWebhookKeys([]byte("0123456789abcdef0123456789abcdef"))
	base := k.Secret("site", "form", "id1")
	if !strings.HasPrefix(base, "whsec_") {
		t.Fatalf("secret %q has no whsec_ prefix", base[:6])
	}
	raw, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(base, "whsec_"))
	if err != nil || len(raw) != 32 {
		t.Fatalf("secret decodes to %d bytes, %v; want 32", len(raw), err)
	}
	if k.Secret("site", "form", "id1") != base {
		t.Error("the secret is not stable")
	}
	for _, o := range []string{k.Secret("other", "form", "id1"), k.Secret("site", "other", "id1"), k.Secret("site", "form", "id2"),
		NewWebhookKeys([]byte("another secret, 32 bytes long ..")).Secret("site", "form", "id1")} {
		if o == base {
			t.Error("two webhooks share a secret")
		}
	}
}

func TestWebhookCode(t *testing.T) {
	k := NewWebhookKeys([]byte("0123456789abcdef0123456789abcdef"))
	code := k.Code("site", "form", "id1", "https://hooks.example.com/x")
	if len(code) != 9 || code[4] != '-' || code != strings.ToUpper(code) {
		t.Fatalf("code = %q, want XXXX-XXXX", code)
	}
	for _, typed := range []string{code, strings.ToLower(code), strings.ReplaceAll(code, "-", ""), "  " + code[:4] + " " + code[5:] + "\n"} {
		if !k.CheckCode("site", "form", "id1", "https://hooks.example.com/x", typed) {
			t.Errorf("CheckCode refuses %q", typed)
		}
	}
	for _, bad := range []string{"", "-", "AAAA-AAAA", code[:8], code + "A"} {
		if bad != code && k.CheckCode("site", "form", "id1", "https://hooks.example.com/x", bad) {
			t.Errorf("CheckCode accepts %q", bad)
		}
	}
	if k.CheckCode("site", "form", "id1", "https://hooks.example.com/y", code) || k.CheckCode("site", "form", "id2", "https://hooks.example.com/x", code) ||
		k.CheckCode("site", "form2", "id1", "https://hooks.example.com/x", code) {
		t.Error("a code confirms another URL, secret or form")
	}
}

// The scheme's own published example, so any Standard Webhooks library
// verifies what Sitebin sends.
func TestSignMatchesStandardWebhooks(t *testing.T) {
	const vector = "MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"
	got := signWebhook("whsec_"+vector, "msg_p5jXN8AQM9LWM0D4loKWxJek", time.Unix(1614265330, 0), []byte(`{"test": 2432232314}`))
	if want := "v1,g0hM9SsE+OTPJTGt/tmIKtSyZlE3uFJELVlNIOLJ1OE="; got != want {
		t.Errorf("signature = %s, want %s", got, want)
	}
}

func webhookSubmission() SubmissionMail {
	in := sampleSubmission()
	in.EventID = "evt_abc"
	return in
}

func sampleSubmission() SubmissionMail {
	return SubmissionMail{
		From: "forms@sitebin.example", FormName: "Contact", FormKey: "k7f3m2q9xaw4npd6", Recipient: "office@example.com",
		SiteID: "siteid", Host: "www.example.com", StopURL: "https://sitebin.example/forms/stop?t=x",
		At: time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC),
		Sub: &Submission{
			Fields: []Field{{"name", "Anna <b>"}, {"topics", "a"}, {"topics", "b"}},
			Files:  []File{{Field: "cv", Filename: "cv.pdf", ContentType: "application/pdf", Data: []byte("%PDF secret-content")}},
		},
	}
}

// attachedJSON is the submission.json a built mail carries.
func attachedJSON(t *testing.T, m Mail) []byte {
	t.Helper()
	msg, err := mail.ReadMessage(bytes.NewReader(m.Data))
	if err != nil {
		t.Fatal(err)
	}
	_, params, _ := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	mr := multipart.NewReader(msg.Body, params["boundary"])
	for {
		p, err := mr.NextRawPart()
		if err != nil {
			t.Fatal("no submission.json in the mail")
		}
		if p.FileName() == "submission.json" {
			var raw bytes.Buffer
			raw.ReadFrom(base64.NewDecoder(base64.StdEncoding, p))
			return raw.Bytes()
		}
	}
}

func TestWebhookBodyIsTheAttachment(t *testing.T) {
	in := webhookSubmission()
	m, err := BuildSubmission(in)
	if err != nil {
		t.Fatal(err)
	}
	body, err := SubmissionJSON(in)
	if err != nil {
		t.Fatal(err)
	}
	if att := attachedJSON(t, m); !bytes.Equal(att, body) {
		t.Errorf("the webhook body differs from the attachment:\n%s\n%s", body, att)
	}
	var j map[string]any
	if err := json.Unmarshal(body, &j); err != nil {
		t.Fatal(err)
	}
	if j["id"] != "evt_abc" || j["version"] != 1.0 || j["submitted_at"] != "2026-12-22T10:15:00Z" {
		t.Errorf("body = %s", body)
	}
	if bytes.Contains(body, []byte("secret-content")) || bytes.Contains(body, []byte(base64.StdEncoding.EncodeToString([]byte("%PDF secret-content")))) {
		t.Error("the body carries a file's content")
	}
	if !bytes.Contains(body, []byte(`"filename": "cv.pdf"`)) || !bytes.Contains(body, []byte(`"size": 19`)) {
		t.Errorf("the body does not name the file:\n%s", body)
	}
	if bytes.Contains(body, []byte("office@example.com")) {
		t.Error("the body carries the recipient")
	}
}

// Without a webhook the attachment is what it always was.
func TestAttachmentWithoutAWebhookHasNoID(t *testing.T) {
	m, err := BuildSubmission(sampleSubmission())
	if err != nil {
		t.Fatal(err)
	}
	var j map[string]json.RawMessage
	json.Unmarshal(attachedJSON(t, m), &j)
	keys := make([]string, 0, len(j))
	for k := range j {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if strings.Join(keys, ",") != "fields,files,form,site,submitted_at,version" {
		t.Errorf("submission.json keys = %v", keys)
	}
}

func TestMailSaysWhenTheWebhookFails(t *testing.T) {
	in := webhookSubmission()
	in.WebhookNote = WebhookFailureNote(3, "the endpoint answered HTTP 500")
	m, err := BuildSubmission(in)
	if err != nil {
		t.Fatal(err)
	}
	// unfold quoted-printable's soft line breaks
	text := strings.ReplaceAll(string(m.Data), "=\r\n", "")
	want := "This form's webhook did not accept the last 3 messages (the endpoint answered HTTP 500). They were delivered by email only."
	if !strings.Contains(text, want) {
		t.Errorf("the mail does not say it:\n%s", text)
	}
	if got := WebhookFailureNote(1, "x"); got != "This form's webhook did not accept the last message (x). It was delivered by email only." {
		t.Errorf("one failure: %q", got)
	}
	if WebhookFailureNote(0, "x") != "" {
		t.Error("a note without a failure")
	}
	in.WebhookNote = ""
	m, _ = BuildSubmission(in)
	if strings.Contains(string(m.Data), "webhook") {
		t.Error("the mail speaks of a webhook that did not fail")
	}
}

func TestVerificationAndTestBodies(t *testing.T) {
	at := time.Date(2026, 12, 22, 10, 15, 0, 0, time.UTC)
	src := WebhookSource{FormName: "Contact", FormKey: "k1", SiteID: "siteid", Host: "www.example.com"}
	b, err := VerificationJSON(src, "evt_v", "ABCD-EFGH", "https://sitebin.example/report", at)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		ID, Message string
		Code        string `json:"verification_code"`
		Test        bool
		Form        struct{ Key, Name string }
		Site        struct{ ID, Host string }
		Fields      []Field
		Files       []any
	}
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatal(err)
	}
	if v.ID != "evt_v" || v.Code != "ABCD-EFGH" || v.Test || v.Form.Key != "k1" || v.Site.Host != "www.example.com" || v.Fields == nil || len(v.Fields) != 0 || v.Files == nil {
		t.Errorf("verification = %s", b)
	}
	if !strings.Contains(v.Message, "www.example.com") || !strings.Contains(v.Message, "https://sitebin.example/report") {
		t.Errorf("message = %q", v.Message)
	}
	if b, _ := VerificationJSON(src, "evt_v", "ABCD-EFGH", "", at); strings.Contains(string(b), "Report abuse") {
		t.Errorf("an instance without a report page names one: %s", b)
	}
	b, err = TestJSON(src, "evt_t", at)
	if err != nil {
		t.Fatal(err)
	}
	v.Code, v.Message = "", ""
	json.Unmarshal(b, &v)
	if v.ID != "evt_t" || !v.Test || v.Code != "" || len(v.Fields) == 0 {
		t.Errorf("test = %s", b)
	}
}
