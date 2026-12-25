package forms

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base32"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"golang.org/x/net/idna"
)

// A form's webhook: the URL that gets each submission as a signed JSON POST,
// beside the mail. This file holds its rules, its secret, its verification
// code and its bodies; webhooksend.go makes one request, webhookqueue.go the
// attempts.

const maxWebhookURL = 2048

// ErrBadWebhook refuses a webhook URL.
var ErrBadWebhook = errors.New("the webhook must be an https:// address with a host name, such as https://hooks.example.com/contact, on port 443 or 8443, without a user name or a # part")

// CleanWebhookURL validates a webhook URL and returns it with its scheme and
// host in their ASCII, lowercase form. The host is a DNS name with a dot: an
// address in any notation is refused, and so is a single label, which names
// this machine or a container beside it. Where the name leads is decided when
// it is dialled (netguard).
func CleanWebhookURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > maxWebhookURL || hasControl(s) || strings.ContainsAny(s, "\\#") {
		return "", ErrBadWebhook
	}
	u, err := url.Parse(s)
	if err != nil || u.Scheme != "https" || u.Opaque != "" || u.User != nil || strings.HasSuffix(u.Host, ":") {
		return "", ErrBadWebhook
	}
	port := u.Port()
	if port != "" && port != "443" && port != "8443" {
		return "", ErrBadWebhook
	}
	host, err := idna.Lookup.ToASCII(strings.TrimSuffix(u.Hostname(), "."))
	if err != nil {
		return "", ErrBadWebhook
	}
	labels := strings.Split(host, ".")
	last := labels[len(labels)-1]
	// Every top-level domain starts with a letter; the last part of an IPv4
	// address, decimal, octal or hexadecimal, starts with a digit.
	if len(labels) < 2 || slices.Contains(labels, "") || last[0] < 'a' || last[0] > 'z' {
		return "", ErrBadWebhook
	}
	u.Host = host
	if port != "" {
		u.Host += ":" + port
	}
	out := u.String()
	if len(out) > maxWebhookURL {
		return "", ErrBadWebhook
	}
	return out, nil
}

// WebhookKeys derives every webhook's secret and verification code from the
// instance secret. Neither is stored: the site keeps a random id for each, and
// a new id makes a new one.
type WebhookKeys struct{ secret []byte }

func NewWebhookKeys(instanceSecret []byte) WebhookKeys { return WebhookKeys{secret: instanceSecret} }

// webhookSecretPrefix marks the secret as the Standard Webhooks libraries
// expect it.
const webhookSecretPrefix = "whsec_"

func (k WebhookKeys) derive(label string, parts ...string) []byte {
	m := hmac.New(sha256.New, []byte(deriveKey(k.secret, label)))
	// Ids and keys never contain '|'; a URL may, and always goes last.
	m.Write([]byte(strings.Join(parts, "|")))
	return m.Sum(nil)
}

// Secret is the signing secret of viewID's form formKey under secretID.
func (k WebhookKeys) Secret(viewID, formKey, secretID string) string {
	return webhookSecretPrefix + base64.StdEncoding.EncodeToString(k.derive("forms:webhook:secret", viewID, formKey, secretID))
}

// Code is the verification code for u under codeID: 40 bits as XXXX-XXXX,
// without the characters people mix up (base32 has no 0, 1, 8 or 9).
func (k WebhookKeys) Code(viewID, formKey, codeID, u string) string {
	c := base32.StdEncoding.EncodeToString(k.derive("forms:webhook:code", viewID, formKey, codeID, u))
	return c[:4] + "-" + c[4:8]
}

// CheckCode reports whether typed is the code for u. Case, spaces and dashes
// do not matter.
func (k WebhookKeys) CheckCode(viewID, formKey, codeID, u, typed string) bool {
	norm := func(s string) []byte {
		return []byte(strings.ToUpper(strings.NewReplacer("-", "", " ", "", "\t", "", "\n", "", "\r", "").Replace(s)))
	}
	return hmac.Equal(norm(typed), norm(k.Code(viewID, formKey, codeID, u)))
}

// signWebhook is one signature of the Standard Webhooks scheme: HMAC-SHA256
// over "id.timestamp.body", keyed with the bytes behind the secret's prefix.
func signWebhook(secret, id string, at time.Time, body []byte) string {
	key, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, webhookSecretPrefix))
	if err != nil {
		key = []byte(secret) // never: every secret comes from Secret
	}
	m := hmac.New(sha256.New, key)
	m.Write([]byte(id + "." + strconv.FormatInt(at.Unix(), 10) + "."))
	m.Write(body)
	return "v1," + base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// WebhookSource says which form a verification or test request is about.
type WebhookSource struct {
	FormName, FormKey string
	SiteID, Host      string
}

func (s WebhookSource) submission(id string, at time.Time) jsonSubmission {
	return jsonSubmission{
		ID:          id,
		Version:     1,
		Form:        jsonForm{Key: s.FormKey, Name: s.FormName},
		Site:        jsonSite{ID: s.SiteID, Host: s.Host},
		SubmittedAt: at.UTC().Truncate(time.Second),
		Fields:      []Field{},
		Files:       []jsonFile{},
	}
}

// VerificationJSON is the one body an unverified URL gets. It carries the
// code, says who sends it, and where to report it (report is a URL or an
// address, or "").
func VerificationJSON(s WebhookSource, id, code, report string, at time.Time) ([]byte, error) {
	j := s.submission(id, at)
	j.VerificationCode = code
	j.Message = fmt.Sprintf("Someone who manages the website %s wants its form \"%s\" to send submissions to this address. "+
		"To agree, enter the verification code in the form's webhook settings. "+
		"If you did not expect this, ignore it: nothing else is sent without the code.", s.Host, s.FormName)
	if report != "" {
		j.Message += " Report abuse: " + report
	}
	return encodeSubmission(j)
}

// TestJSON is the body of a test: a sample submission that says it is one.
func TestJSON(s WebhookSource, id string, at time.Time) ([]byte, error) {
	j := s.submission(id, at)
	j.Test = true
	j.Fields = []Field{
		{Name: "name", Value: "Test"},
		{Name: "email", Value: "test@example.com"},
		{Name: "message", Value: "This is a test from Sitebin."},
	}
	return encodeSubmission(j)
}

// SubmissionJSON is the machine-readable copy of a submission: the mail's
// submission.json, and byte for byte the webhook's body. Files are named and
// hashed, never included. The client IP is deliberately not in it: the owner
// gets what the person typed, nothing more.
func SubmissionJSON(in SubmissionMail) ([]byte, error) {
	j := WebhookSource{FormName: in.FormName, FormKey: in.FormKey, SiteID: in.SiteID, Host: in.Host}.submission(in.EventID, in.At)
	if in.Sub.Fields != nil {
		j.Fields = in.Sub.Fields
	}
	for _, f := range in.Sub.Files {
		sum := sha256.Sum256(f.Data)
		j.Files = append(j.Files, jsonFile{Field: f.Field, Filename: f.Filename, ContentType: f.ContentType, Size: len(f.Data), SHA256: hex.EncodeToString(sum[:])})
	}
	return encodeSubmission(j)
}

// WebhookFailureNote is the line a submission mail carries while the form's
// webhook fails: how the owner hears of messages that only the mail
// delivered. "" when nothing failed.
func WebhookFailureNote(inARow int, reason string) string {
	switch {
	case inARow <= 0:
		return ""
	case inARow == 1:
		return "This form's webhook did not accept the last message (" + reason + "). It was delivered by email only."
	}
	return "This form's webhook did not accept the last " + strconv.Itoa(inARow) + " messages (" + reason + "). They were delivered by email only."
}
