package forms

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/netguard"
)

// What a webhook request is about (X-Sitebin-Event).
const (
	WebhookSubmission   = "submission"
	WebhookTest         = "test"
	WebhookVerification = "verification"
)

const (
	webhookTimeout     = 10 * time.Second // one attempt, from the name's lookup to the answer
	webhookDialTimeout = 5 * time.Second
	webhookAnswerBytes = 16 << 10 // of headers, and of a body that is thrown away
)

// WebhookRequest is one attempt at one event.
type WebhookRequest struct {
	URL     string
	Event   string   // WebhookSubmission, WebhookTest or WebhookVerification
	ID      string   // the same for every attempt: the receiver's key for duplicates
	Secrets []string // the current secret, and during a rotation the one before
	Body    []byte
}

// WebhookResult is what became of an attempt. Reason is one of a few fixed
// sentences, "" for a success: never the endpoint's answer, an address or the
// system's error.
type WebhookResult struct {
	Status int // the HTTP status, 0 without an answer
	Reason string
}

// OK reports a 2xx answer.
func (r WebhookResult) OK() bool { return r.Status >= 200 && r.Status <= 299 }

// WebhookPoster makes one attempt. httpapi holds one; its tests swap in a
// recording fake.
type WebhookPoster interface {
	Post(ctx context.Context, r WebhookRequest) WebhookResult
}

// WebhookClient is the WebhookPoster that posts over HTTPS.
type WebhookClient struct {
	client  *http.Client
	timeout time.Duration
}

// NewWebhookClient returns a client that connects only where g allows.
func NewWebhookClient(g *netguard.Guard) *WebhookClient {
	return newWebhookClient(g.Dialer(webhookDialTimeout), &tls.Config{}, webhookTimeout)
}

func newWebhookClient(d *net.Dialer, tlsCfg *tls.Config, timeout time.Duration) *WebhookClient {
	tlsCfg.MinVersion = tls.VersionTLS12
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &WebhookClient{
		timeout: timeout,
		client: &http.Client{
			// A redirect is an answer like any other, and not a success: the
			// next address would be one nobody verified.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				// No Proxy, not even the environment's: the dialer would then
				// check the proxy's address and not the endpoint's.
				DialContext:            d.DialContext,
				TLSClientConfig:        tlsCfg,
				TLSHandshakeTimeout:    webhookDialTimeout,
				DisableKeepAlives:      true,
				DisableCompression:     true,
				MaxResponseHeaderBytes: webhookAnswerBytes,
				Protocols:              &protocols,
			},
		},
	}
}

func (c *WebhookClient) Post(ctx context.Context, r WebhookRequest) WebhookResult {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, r.URL, bytes.NewReader(r.Body))
	if err != nil {
		return WebhookResult{Reason: webhookFailure(err)}
	}
	now := time.Now()
	sigs := make([]string, 0, len(r.Secrets))
	for _, s := range r.Secrets {
		sigs = append(sigs, signWebhook(s, r.ID, now, r.Body))
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Sitebin-Webhooks")
	req.Header.Set("X-Sitebin-Event", r.Event)
	req.Header.Set("Webhook-Id", r.ID)
	req.Header.Set("Webhook-Timestamp", strconv.FormatInt(now.Unix(), 10))
	req.Header.Set("Webhook-Signature", strings.Join(sigs, " "))
	res, err := c.client.Do(req)
	if err != nil {
		return WebhookResult{Reason: webhookFailure(err)}
	}
	defer res.Body.Close()
	// Read a little of the answer, so a well-behaved server is not cut off,
	// and keep none of it.
	io.Copy(io.Discard, io.LimitReader(res.Body, webhookAnswerBytes))
	out := WebhookResult{Status: res.StatusCode}
	switch {
	case out.OK():
	case res.StatusCode >= 300 && res.StatusCode <= 399:
		out.Reason = fmt.Sprintf("the endpoint answered with a redirect (HTTP %d), which is not followed", res.StatusCode)
	default:
		out.Reason = fmt.Sprintf("the endpoint answered HTTP %d", res.StatusCode)
	}
	return out
}

// webhookFailure is err as the form's owner may read it. net/http's errors
// quote the URL and the address, which belong in no log and no answer. A name
// that does not exist and one that leads to a refused address are the same
// sentence: told apart, they would answer questions about the names of this
// instance's inner network.
func webhookFailure(err error) string {
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var ne net.Error
	switch {
	case errors.Is(err, netguard.ErrBlocked), errors.As(err, &dns):
		return "the host name does not lead to a public address"
	case errors.As(err, &cert):
		return "the endpoint's TLS certificate is not valid for its address"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "the endpoint did not answer in time"
	}
	return "the endpoint could not be reached"
}
