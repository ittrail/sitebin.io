package forms

import (
	"bytes"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"net/textproto"
	"strings"
	"time"
	"unicode"
)

//go:embed templates/*.html
var templateFS embed.FS

var mailTmpl = template.Must(template.ParseFS(templateFS, "templates/*.html"))

// Mail is a message ready for SMTP: the envelope and the RFC 5322 bytes.
type Mail struct {
	From string // envelope sender: the instance's address
	To   string // envelope recipient
	Data []byte // CRLF line endings throughout
}

// SubmissionMail is everything a forwarded submission is built from.
type SubmissionMail struct {
	From      string // SITEBIN_FORMS_SMTP_FROM
	FormName  string
	FormKey   string
	Recipient string
	SiteID    string // the site's view id
	Host      string // the host the form was submitted on
	StopURL   string
	At        time.Time
	Sub       *Submission
	// EventID identifies the submission to the form's webhook; "" without one.
	EventID string
	// WebhookNote is a line on the webhook's failures (WebhookFailureNote),
	// or "". It never holds anything a visitor or the endpoint wrote.
	WebhookNote string
}

// ConfirmationMail asks a recipient to accept a form's submissions.
type ConfirmationMail struct {
	From       string
	FormName   string
	Recipient  string
	Host       string
	ConfirmURL string
	At         time.Time
	// AccountWide says that confirming also lets the other forms of the
	// account that owns the site send to this address without asking again,
	// so the recipient learns what the click covers.
	AccountWide bool
}

// ErrHeader refuses a header value that carries a line break.
var ErrHeader = errors.New("a header value contains a line break")

const maxSubjectRunes = 200

func headerSafe(vals ...string) error {
	for _, v := range vals {
		if strings.ContainsAny(v, "\r\n") {
			return ErrHeader
		}
	}
	return nil
}

type header struct{ k, v string }

type attachment struct {
	name, contentType string
	data              []byte
}

// mailView is what the HTML templates and the text builders read.
type mailView struct {
	Preheader   string
	FormName    string
	Host        string
	Recipient   string
	Fields      []viewField
	Files       []viewFile
	At          string
	StopURL     string
	ConfirmURL  string
	ReplyHint   bool
	AccountWide bool
	WebhookNote string
}

type viewField struct {
	Label string
	Lines []string
	Empty bool
}

type viewFile struct{ Name, Size string }

// BuildSubmission builds the mail that forwards one submission. It is plain
// text on purpose, with no HTML part: Microsoft 365 put every HTML version of
// it in Junk or quarantine once a visitor wrote an ordinary request for a
// quote, and delivered the same content as text.
func BuildSubmission(in SubmissionMail) (Mail, error) {
	if err := headerSafe(in.From, in.FormName, in.Recipient, in.SiteID, in.StopURL); err != nil {
		return Mail{}, err
	}
	subject := "New message via " + in.FormName
	if s := cleanSubject(in.Sub.Control["_subject"]); s != "" {
		subject = s
	}
	replyTo := replyAddress(in.Sub.Fields, in.Recipient)
	v := mailView{
		FormName:  in.FormName,
		Host:      in.Host,
		At:        in.At.UTC().Format("2 Jan 2006, 15:04 UTC"),
		StopURL:   in.StopURL,
		ReplyHint: replyTo != "",

		WebhookNote: in.WebhookNote,
	}
	for _, f := range in.Sub.Fields {
		lines := strings.Split(strings.ReplaceAll(f.Value, "\r\n", "\n"), "\n")
		v.Fields = append(v.Fields, viewField{Label: fieldLabel(f.Name), Lines: lines, Empty: strings.TrimSpace(f.Value) == ""})
	}
	for _, f := range in.Sub.Files {
		v.Files = append(v.Files, viewFile{Name: f.Filename, Size: SizeLabel(int64(len(f.Data)))})
	}
	js, err := SubmissionJSON(in)
	if err != nil {
		return Mail{}, err
	}
	hs := []header{
		{"From", (&mail.Address{Name: in.FormName, Address: in.From}).String()},
		{"To", (&mail.Address{Address: in.Recipient}).String()},
	}
	if replyTo != "" {
		hs = append(hs, header{"Reply-To", (&mail.Address{Address: replyTo}).String()})
	}
	hs = append(hs,
		header{"Subject", mime.QEncoding.Encode("utf-8", subject)},
		header{"Date", in.At.UTC().Format(time.RFC1123Z)},
		header{"Message-ID", messageID(in.From)},
		header{"List-Unsubscribe", "<" + in.StopURL + ">"},
		header{"List-Unsubscribe-Post", "List-Unsubscribe=One-Click"},
		header{"X-Sitebin-Site", in.SiteID},
	)
	atts := make([]attachment, 0, len(in.Sub.Files)+1)
	for _, f := range in.Sub.Files {
		atts = append(atts, attachment{name: f.Filename, contentType: f.ContentType, data: f.Data})
	}
	atts = append(atts, attachment{name: "submission.json", contentType: "application/json", data: js})
	data, err := compose(hs, submissionText(v), "", atts)
	return Mail{From: in.From, To: in.Recipient, Data: data}, err
}

// BuildConfirmation builds the one mail that asks a recipient to accept a
// form's submissions. Its sender is always "Sitebin": the person who created
// the form does not get to choose who this mail appears to come from.
func BuildConfirmation(in ConfirmationMail) (Mail, error) {
	if err := headerSafe(in.From, in.FormName, in.Recipient, in.Host, in.ConfirmURL); err != nil {
		return Mail{}, err
	}
	v := mailView{
		FormName:    in.FormName,
		Host:        in.Host,
		Recipient:   in.Recipient,
		ConfirmURL:  in.ConfirmURL,
		At:          in.At.UTC().Format("2 Jan 2006, 15:04 UTC"),
		Preheader:   in.Host + " would like to email you the messages from one of its forms.",
		AccountWide: in.AccountWide,
	}
	var html bytes.Buffer
	if err := mailTmpl.ExecuteTemplate(&html, "confirm.html", v); err != nil {
		return Mail{}, err
	}
	hs := []header{
		{"From", (&mail.Address{Name: "Sitebin", Address: in.From}).String()},
		{"To", (&mail.Address{Address: in.Recipient}).String()},
		{"Subject", mime.QEncoding.Encode("utf-8", "Confirm form messages from "+in.Host)},
		{"Date", in.At.UTC().Format(time.RFC1123Z)},
		{"Message-ID", messageID(in.From)},
	}
	data, err := compose(hs, confirmText(v), html.String(), nil)
	return Mail{From: in.From, To: in.Recipient, Data: data}, err
}

// Notice is a plain-text mail from the instance to its own operator: the
// abuse alerts. Plain text for the reason the submission mail is — Microsoft
// 365 quarantines this server's HTML mail — and because an alert is read, not
// looked at.
type Notice struct {
	From    string // SITEBIN_FORMS_SMTP_FROM
	To      string
	Subject string
	Text    string
	At      time.Time
}

// BuildNotice builds a Notice. Its sender is "Sitebin", and it says it was
// generated, so an auto-responder does not answer it.
func BuildNotice(n Notice) (Mail, error) {
	if err := headerSafe(n.From, n.To); err != nil {
		return Mail{}, err
	}
	hs := []header{
		{"From", (&mail.Address{Name: "Sitebin", Address: n.From}).String()},
		{"To", (&mail.Address{Address: n.To}).String()},
		{"Subject", mime.QEncoding.Encode("utf-8", cleanSubject(n.Subject))},
		{"Date", n.At.UTC().Format(time.RFC1123Z)},
		{"Message-ID", messageID(n.From)},
		{"Auto-Submitted", "auto-generated"},
	}
	data, err := compose(hs, n.Text, "", nil)
	return Mail{From: n.From, To: n.To, Data: data}, err
}

func submissionText(v mailView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "New message via %s on %s\n\n", v.FormName, v.Host)
	for _, f := range v.Fields {
		if len(f.Lines) == 1 {
			fmt.Fprintf(&b, "%s: %s\n", f.Label, f.Lines[0])
			continue
		}
		fmt.Fprintf(&b, "%s:\n", f.Label)
		for _, l := range f.Lines {
			fmt.Fprintf(&b, "    %s\n", l)
		}
	}
	if len(v.Files) > 0 {
		b.WriteString("\nAttachments:\n")
		for _, f := range v.Files {
			fmt.Fprintf(&b, "    %s (%s)\n", f.Name, f.Size)
		}
	}
	b.WriteString("\n-- \n")
	fmt.Fprintf(&b, "Sent %s through the form \"%s\" on %s.\n", v.At, v.FormName, v.Host)
	if v.ReplyHint {
		b.WriteString("Reply to this email to answer the sender directly.\n")
	}
	if v.WebhookNote != "" {
		b.WriteString(v.WebhookNote + "\n")
	}
	fmt.Fprintf(&b, "Stop emails from this form: %s\n", v.StopURL)
	return b.String()
}

// accountWideText is what a confirmation also covers on a site an account
// owns; the HTML part says the same.
const accountWideText = "Confirming also lets the other forms of the same Sitebin account send to this address without asking you again."

func confirmText(v mailView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s would like to send the messages of its form \"%s\" to this address (%s).\n\n", v.Host, v.FormName, v.Recipient)
	fmt.Fprintf(&b, "To agree, open this link within 7 days:\n%s\n\n", v.ConfirmURL)
	if v.AccountWide {
		b.WriteString(accountWideText + "\n\n")
	}
	b.WriteString("If you did not expect this email, ignore it. Nothing is sent to you unless you confirm,\n")
	b.WriteString("and every message you receive carries a link to stop them.\n\n-- \nSitebin\n")
	return b.String()
}

type jsonForm struct {
	Key  string `json:"key"`
	Name string `json:"name"`
}

type jsonSite struct {
	ID   string `json:"id"`
	Host string `json:"host"`
}

type jsonFile struct {
	Field       string `json:"field"`
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Size        int    `json:"size"`
	SHA256      string `json:"sha256"`
}

type jsonSubmission struct {
	// ID is the event id of a form with a webhook, in the mail's copy and the
	// request alike, so a message missing on one side is found on the other.
	ID          string     `json:"id,omitempty"`
	Version     int        `json:"version"`
	Form        jsonForm   `json:"form"`
	Site        jsonSite   `json:"site"`
	SubmittedAt time.Time  `json:"submitted_at"`
	Fields      []Field    `json:"fields"`
	Files       []jsonFile `json:"files"`
	// A webhook's test and verification requests only.
	Test             bool   `json:"test,omitempty"`
	VerificationCode string `json:"verification_code,omitempty"`
	Message          string `json:"message,omitempty"`
}

// encodeSubmission writes j the way both the attachment and the webhook carry
// it: indented, with HTML's characters left alone.
func encodeSubmission(j jsonSubmission) ([]byte, error) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(j); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// compose assembles the MIME tree: multipart/mixed holding the body, then the
// attachments. With HTML the body is a multipart/alternative (text, then HTML:
// clients show the last one they can render); without it, as for the
// submission mail, it is the text part alone.
func compose(hs []header, text, html string, atts []attachment) ([]byte, error) {
	var body bytes.Buffer
	mixed := multipart.NewWriter(&body)
	if html == "" {
		if err := writeQP(mixed, "text/plain; charset=utf-8", text); err != nil {
			return nil, err
		}
	} else {
		var alt bytes.Buffer
		altw := multipart.NewWriter(&alt)
		if err := writeQP(altw, "text/plain; charset=utf-8", text); err != nil {
			return nil, err
		}
		if err := writeQP(altw, "text/html; charset=utf-8", html); err != nil {
			return nil, err
		}
		if err := altw.Close(); err != nil {
			return nil, err
		}
		p, err := mixed.CreatePart(textproto.MIMEHeader{
			"Content-Type": {mime.FormatMediaType("multipart/alternative", map[string]string{"boundary": altw.Boundary()})},
		})
		if err != nil {
			return nil, err
		}
		if _, err := p.Write(alt.Bytes()); err != nil {
			return nil, err
		}
	}
	for _, a := range atts {
		name := safeFilename(a.name)
		// a.contentType may already carry its own parameters (an uploaded .txt
		// is "text/plain; charset=utf-8"): FormatMediaType rejects a mediatype
		// argument with a ";" in it and silently answers "", so parse first and
		// merge "name" into whatever params came with it.
		base, params, err := mime.ParseMediaType(a.contentType)
		if err != nil {
			base, params = a.contentType, nil
		}
		if params == nil {
			params = map[string]string{}
		}
		params["name"] = name
		ct := mime.FormatMediaType(base, params)
		if ct == "" {
			ct = mime.FormatMediaType("application/octet-stream", map[string]string{"name": name})
		}
		w, err := mixed.CreatePart(textproto.MIMEHeader{
			"Content-Type":              {ct},
			"Content-Disposition":       {mime.FormatMediaType("attachment", map[string]string{"filename": name})},
			"Content-Transfer-Encoding": {"base64"},
		})
		if err != nil {
			return nil, err
		}
		if err := writeBase64(w, a.data); err != nil {
			return nil, err
		}
	}
	if err := mixed.Close(); err != nil {
		return nil, err
	}

	var out bytes.Buffer
	for _, h := range hs {
		writeHeader(&out, h.k, h.v)
	}
	writeHeader(&out, "MIME-Version", "1.0")
	writeHeader(&out, "Content-Type", mime.FormatMediaType("multipart/mixed", map[string]string{"boundary": mixed.Boundary()}))
	out.WriteString("\r\n")
	out.Write(body.Bytes())
	return out.Bytes(), nil
}

// writeQP writes one text part, quoted-printable. In text mode the encoder
// turns every line break into CRLF, so the templates may use plain \n.
func writeQP(mw *multipart.Writer, contentType, s string) error {
	w, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Type":              {contentType},
		"Content-Transfer-Encoding": {"quoted-printable"},
	})
	if err != nil {
		return err
	}
	qp := quotedprintable.NewWriter(w)
	if _, err := io.WriteString(qp, s); err != nil {
		return err
	}
	return qp.Close()
}

// writeBase64 writes data base64-encoded in 76-character lines.
func writeBase64(w io.Writer, data []byte) error {
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 76 {
		if _, err := io.WriteString(w, enc[:76]+"\r\n"); err != nil {
			return err
		}
		enc = enc[76:]
	}
	_, err := io.WriteString(w, enc+"\r\n")
	return err
}

// writeHeader writes one header line, folded at spaces past 76 columns.
// Folding inserts CRLF plus a space and never removes a character, so the
// value unfolds to exactly what was given.
func writeHeader(b *bytes.Buffer, k, v string) {
	b.WriteString(k + ":")
	col := len(k) + 1
	for _, word := range strings.Split(v, " ") {
		if col+1+len(word) > 76 && col > len(k)+1 {
			b.WriteString("\r\n")
			col = 0
		}
		b.WriteString(" " + word)
		col += 1 + len(word)
	}
	b.WriteString("\r\n")
}

func messageID(from string) string {
	var r [16]byte
	rand.Read(r[:])
	domain := "sitebin.invalid"
	if i := strings.LastIndexByte(from, '@'); i >= 0 {
		domain = from[i+1:]
	}
	return "<" + hex.EncodeToString(r[:]) + "@" + domain + ">"
}

// cleanSubject flattens a submitted _subject into one line of at most 200
// characters. Control characters become spaces, CR and LF above all.
func cleanSubject(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(s, "\uFFFD"))
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > maxSubjectRunes {
		s = string(r[:maxSubjectRunes])
	}
	return s
}

// replyAddress is the submitted "email" field when it is exactly one address
// and its domain differs from recipient's. Only the bare address is used; a
// display name typed into a form is not worth carrying into a header.
//
// A same-domain match is refused rather than merely unhelpful: an external
// sender whose Reply-To points back into the recipient's own domain is the
// classic business-email-compromise shape, and it is exactly what every site
// owner produces testing their own form with their own address. Microsoft
// 365's advanced phishing filter quarantined a genuine, SPF/DKIM/DMARC-clean
// submission on exactly this pattern.
func replyAddress(fields []Field, recipient string) string {
	for _, f := range fields {
		if strings.EqualFold(f.Name, "email") {
			a, err := mail.ParseAddress(strings.TrimSpace(f.Value))
			if err != nil || strings.ContainsAny(a.Address, "\r\n") {
				return ""
			}
			if strings.EqualFold(addrDomain(a.Address), addrDomain(recipient)) {
				return ""
			}
			return a.Address
		}
	}
	return ""
}

// addrDomain is the part of an address after its last '@', or "" if there is
// none.
func addrDomain(addr string) string {
	i := strings.LastIndexByte(addr, '@')
	if i < 0 {
		return ""
	}
	return addr[i+1:]
}

// safeFilename drops control characters from a filename for the MIME
// headers. The parser already does this; a mail is built from other inputs
// too (the preview tool, tests), and a header must never depend on that.
func safeFilename(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	if s == "" {
		return "attachment"
	}
	return s
}

const maxLabelRunes = 100

// fieldLabel turns a field name into a label: first_name → first name. The
// name is whatever the poster sent, so control characters become spaces (a
// line break must not start a line of its own in the text part) and the
// label is capped.
func fieldLabel(name string) string {
	name = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsControl(r), r == '_', r == '-':
			return ' '
		}
		return r
	}, name)
	if r := []rune(name); len(r) > maxLabelRunes {
		name = string(r[:maxLabelRunes])
	}
	return name
}
