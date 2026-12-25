package forms

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/netguard"
	"github.com/ittrail/sitebin.io/internal/porttest"
)

// localWebhooks is a client that trusts srv and may reach it: the guard is
// what these tests leave out, TestWebhookClientKeepsTheGuard puts it back.
func localWebhooks(srv *httptest.Server) *WebhookClient {
	pool := x509.NewCertPool()
	pool.AddCert(srv.Certificate())
	return newWebhookClient(&net.Dialer{Timeout: time.Second}, &tls.Config{RootCAs: pool, ServerName: "example.com"}, 2*time.Second)
}

func TestWebhookRequest(t *testing.T) {
	var got *http.Request
	var body []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ = io.ReadAll(r.Body)
		w.WriteHeader(204)
	}))
	defer srv.Close()
	k := NewWebhookKeys([]byte("0123456789abcdef0123456789abcdef"))
	now, before := k.Secret("s", "f", "new"), k.Secret("s", "f", "old")
	res := localWebhooks(srv).Post(context.Background(), WebhookRequest{
		URL: srv.URL + "/catch?k=1", Event: WebhookSubmission, ID: "evt_1", Secrets: []string{now, before}, Body: []byte(`{"a":1}`),
	})
	if !res.OK() || res.Status != 204 || res.Reason != "" {
		t.Fatalf("result = %+v", res)
	}
	if got.Method != "POST" || got.URL.RequestURI() != "/catch?k=1" || string(body) != `{"a":1}` || got.ContentLength != 7 {
		t.Errorf("request = %s %s %q", got.Method, got.URL.RequestURI(), body)
	}
	h := got.Header
	if h.Get("Content-Type") != "application/json" || h.Get("Webhook-Id") != "evt_1" || h.Get("X-Sitebin-Event") != "submission" || !strings.HasPrefix(h.Get("User-Agent"), "Sitebin") {
		t.Errorf("headers = %v", h)
	}
	sec, err := strconv.ParseInt(h.Get("Webhook-Timestamp"), 10, 64)
	if err != nil || time.Since(time.Unix(sec, 0)).Abs() > time.Minute {
		t.Errorf("timestamp = %q", h.Get("Webhook-Timestamp"))
	}
	at := time.Unix(sec, 0)
	if want := signWebhook(now, "evt_1", at, body) + " " + signWebhook(before, "evt_1", at, body); h.Get("Webhook-Signature") != want {
		t.Errorf("signature = %q, want %q", h.Get("Webhook-Signature"), want)
	}
	for name, v := range h {
		if strings.Contains(strings.Join(v, " "), "whsec_") {
			t.Errorf("%s carries the secret", name)
		}
	}
}

func TestWebhookAnswers(t *testing.T) {
	var followed atomic.Bool
	mux := http.NewServeMux()
	for _, code := range []int{200, 202, 400, 404, 410, 500} {
		mux.HandleFunc(fmt.Sprintf("/%d", code), func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			io.WriteString(w, "internal-detail")
		})
	}
	mux.HandleFunc("/redirect", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/target", 307) })
	mux.HandleFunc("/target", func(http.ResponseWriter, *http.Request) { followed.Store(true) })
	mux.HandleFunc("/bigheader", func(w http.ResponseWriter, _ *http.Request) { w.Header().Set("X-Big", strings.Repeat("a", 64<<10)) })
	mux.HandleFunc("/endless", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		for r.Context().Err() == nil {
			if _, err := w.Write(make([]byte, 32<<10)); err != nil {
				return
			}
		}
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	c := localWebhooks(srv)
	for path, want := range map[string]WebhookResult{
		"/200":      {Status: 200},
		"/202":      {Status: 202},
		"/400":      {Status: 400, Reason: "the endpoint answered HTTP 400"},
		"/404":      {Status: 404, Reason: "the endpoint answered HTTP 404"},
		"/410":      {Status: 410, Reason: "the endpoint answered HTTP 410"},
		"/500":      {Status: 500, Reason: "the endpoint answered HTTP 500"},
		"/redirect": {Status: 307, Reason: "the endpoint answered with a redirect (HTTP 307), which is not followed"},
	} {
		if got := c.Post(context.Background(), WebhookRequest{URL: srv.URL + path, Event: WebhookTest, ID: "e", Body: []byte("{}")}); got != want {
			t.Errorf("%s = %+v, want %+v", path, got, want)
		}
	}
	if followed.Load() {
		t.Error("a redirect was followed")
	}
	if got := c.Post(context.Background(), WebhookRequest{URL: srv.URL + "/bigheader", Event: WebhookTest, ID: "e", Body: []byte("{}")}); got.OK() {
		t.Error("64 KiB of headers were read")
	}
	// An answer that never ends is a success after its status; reading it stops.
	start := time.Now()
	if got := c.Post(context.Background(), WebhookRequest{URL: srv.URL + "/endless", Event: WebhookTest, ID: "e", Body: []byte("{}")}); !got.OK() || time.Since(start) > 1500*time.Millisecond {
		t.Errorf("an endless answer = %+v after %v", got, time.Since(start))
	}
}

func TestWebhookFailuresAreFixedSentences(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	defer srv.Close()
	defer close(release)
	c := localWebhooks(srv)
	c.timeout = 200 * time.Millisecond
	if got := c.Post(context.Background(), WebhookRequest{URL: srv.URL, ID: "e"}); got.Reason != "the endpoint did not answer in time" || got.Status != 0 {
		t.Errorf("a silent endpoint = %+v", got)
	}

	strange := newWebhookClient(&net.Dialer{Timeout: time.Second}, &tls.Config{}, 2*time.Second) // trusts only the system's roots
	if got := strange.Post(context.Background(), WebhookRequest{URL: srv.URL, ID: "e"}); got.Reason != "the endpoint's TLS certificate is not valid for its address" {
		t.Errorf("an unknown certificate = %+v", got)
	}

	if got := c.Post(context.Background(), WebhookRequest{URL: "https://" + porttest.Hold(t).Addr(), ID: "e"}); got.Reason != "the endpoint could not be reached" {
		t.Errorf("a closed port = %+v", got)
	}

	plain := httptest.NewServer(http.NotFoundHandler())
	defer plain.Close()
	if got := c.Post(context.Background(), WebhookRequest{URL: "https://" + plain.Listener.Addr().String(), ID: "e"}); got.Reason != "the endpoint could not be reached" {
		t.Errorf("a server without TLS = %+v", got)
	}
}

// A name that leads to a refused address and a name that does not exist read
// alike, so nobody can ask this instance about its inner network's names.
func TestWebhookClientKeepsTheGuard(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits.Add(1) }))
	defer srv.Close()
	c := NewWebhookClient(netguard.New(nil))
	blocked := c.Post(context.Background(), WebhookRequest{URL: srv.URL, ID: "e"})
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	byName := c.Post(context.Background(), WebhookRequest{URL: "https://localhost:" + port, ID: "e"})
	unknown := webhookFailure(&net.DNSError{Err: "no such host", Name: "nowhere.example.com", IsNotFound: true})
	const want = "the host name does not lead to a public address"
	if blocked.Reason != want || byName.Reason != want || unknown != want {
		t.Errorf("blocked = %q, by name = %q, unknown = %q", blocked.Reason, byName.Reason, unknown)
	}
	if hits.Load() != 0 {
		t.Error("the guard let a request through")
	}
	tr := c.client.Transport.(*http.Transport)
	if tr.Proxy != nil {
		t.Error("a proxy from the environment would be dialled instead of the endpoint, past the guard")
	}
}

func TestWebhookFailureNeverQuotesTheError(t *testing.T) {
	for _, err := range []error{
		errors.New(`Post "https://hooks.example.com/token": something`),
		&net.OpError{Op: "dial", Err: errors.New("connect: 192.31.196.1:443")},
		context.DeadlineExceeded,
	} {
		if got := webhookFailure(err); strings.Contains(got, "hooks.example.com") || strings.Contains(got, "192.31") || got == "" {
			t.Errorf("webhookFailure(%v) = %q", err, got)
		}
	}
}
