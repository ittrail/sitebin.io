package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/analytics"
	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/ext"
	"github.com/ittrail/sitebin.io/internal/httpapi"
	"github.com/ittrail/sitebin.io/internal/store"
	"github.com/ittrail/sitebin.io/web"
)

// The host serve() hands the provider's Init is the writer's side of
// followers' statistics (ext.HitsHost), over the API serve() built: a
// follower's batch is applied as the API's AcceptHits applies it, and the
// salt is the API's WriterSalt, which makes today's and refuses a date
// outside yesterday..tomorrow without making one (never Salts.For, which
// would make one for any date still in its life).
func TestExtHostHitsHost(t *testing.T) {
	withProvider(t, nil) // the API of a writer with no plan to ask
	dir := t.TempDir()
	cfg := dataConfig(t, dir, nil)
	st, secret, err := prepareData(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	api, err := httpapi.New(cfg, st, secret, web.Assets)
	if err != nil {
		t.Fatal(err)
	}
	var host ext.Host = newExtHost(cfg, secret, st, api)
	hh, ok := host.(ext.HitsHost)
	if !ok {
		t.Fatal("the host serve() builds is not an ext.HitsHost")
	}
	if h := host.(extHost); h.api != api || h.st != st || h.sites == nil {
		t.Fatalf("newExtHost left out the API, the store or the sites: %+v", h)
	}

	site, _, err := st.Create()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetAnalytics(site, &store.Analytics{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	date := analytics.LocalDate(now, time.UTC)
	rec := fmt.Sprintf(`{"t":%d,"k":"p","s":"srv","a":%q,"p":"/","v":"0011223344556677"}`,
		now.UnixMilli(), site.ViewID+"."+cfg.ViewDomain)
	batch, err := json.Marshal(map[string]any{
		"boot":  "b1",
		"seq":   1,
		"lines": []analytics.Line{{ViewID: site.ViewID, Date: date, Record: json.RawMessage(rec)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := hh.AcceptHits("node-b", batch); err != nil {
		t.Fatalf("AcceptHits: %v", err)
	}
	api.AnalyticsRecorder().Flush()
	recs, err := analytics.ReadDay(site.Dir(), date)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 1 || recs[0].P != "/" {
		t.Fatalf("the batch's line: %d records %+v, want one for /", len(recs), recs)
	}
	if err := hh.AcceptHits("node-b", []byte(`{"boot":`)); !errors.Is(err, ext.ErrBadBatch) {
		t.Errorf("a broken batch: %v, want ErrBadBatch", err)
	}

	day := func(d int) string { return now.AddDate(0, 0, d).Format("2006-01-02") }
	salt, err := hh.Salt(day(0))
	if err != nil || len(salt) != 32 {
		t.Fatalf("Salt(today) = %d bytes, %v", len(salt), err)
	}
	saltsDir := filepath.Join(dir, "analytics", "salts")
	if onDisk, err := os.ReadFile(filepath.Join(saltsDir, day(0))); err != nil || string(onDisk) != string(salt) {
		t.Errorf("today's salt is not made on disk: %v", err)
	}
	outside := []string{day(-3), day(2)}
	errs := make([]error, len(outside))
	for i, d := range outside {
		_, errs[i] = hh.Salt(d)
	}
	// The window is the writer's clock at the call: across UTC midnight
	// today + 2 becomes tomorrow, so the rows count only when the date held.
	if time.Now().UTC().Format("2006-01-02") != day(0) {
		t.Skip("UTC midnight passed during the test; the window moved")
	}
	for i, d := range outside {
		if !errors.Is(errs[i], analytics.ErrNoSalt) {
			t.Errorf("Salt(%s) = %v, want ErrNoSalt", d, errs[i])
		}
		if _, err := os.Stat(filepath.Join(saltsDir, d)); !os.IsNotExist(err) {
			t.Errorf("a salt for %s was made (%v): Salt is not the API's WriterSalt", d, err)
		}
	}
}

// smtpCatcher is just enough of an SMTP server to take mails: it keeps the
// message of each.
type smtpCatcher struct {
	mu   sync.Mutex
	msgs []string
}

// start serves on a loopback port until the test ends, and answers it.
func (c *smtpCatcher) start(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			go c.serve(conn)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port
}

func (c *smtpCatcher) serve(conn net.Conn) {
	defer conn.Close()
	tp := textproto.NewConn(conn)
	tp.PrintfLine("220 test ESMTP")
	for {
		line, err := tp.ReadLine()
		if err != nil {
			return
		}
		switch up := strings.ToUpper(line); {
		case strings.HasPrefix(up, "DATA"):
			tp.PrintfLine("354 go on")
			b, err := tp.ReadDotBytes()
			if err != nil {
				return
			}
			c.mu.Lock()
			c.msgs = append(c.msgs, string(b))
			c.mu.Unlock()
			tp.PrintfLine("250 taken")
		case strings.HasPrefix(up, "QUIT"):
			tp.PrintfLine("221 bye")
			return
		default:
			tp.PrintfLine("250 ok")
		}
	}
}

func (c *smtpCatcher) taken() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.msgs...)
}

// The host serve() hands the provider's Init mails the operator about the
// cluster (ext.OperatorMailHost) through the API's cluster alerter: a mail
// reaches the instance's alert recipient with the cluster's prefix, and
// without a mailer nothing is sent and the host says so.
func TestExtHostMailsOperator(t *testing.T) {
	var _ ext.OperatorMailHost = extHost{}
	withProvider(t, nil)
	host := func(env map[string]string) ext.OperatorMailHost {
		t.Helper()
		cfg := dataConfig(t, t.TempDir(), env)
		st, secret, err := prepareData(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		api, err := httpapi.New(cfg, st, secret, web.Assets)
		if err != nil {
			t.Fatal(err)
		}
		var h ext.Host = newExtHost(cfg, secret, st, api)
		mh, ok := h.(ext.OperatorMailHost)
		if !ok {
			t.Fatal("the host serve() builds is not an ext.OperatorMailHost")
		}
		return mh
	}

	if host(map[string]string{"SITEBIN_ABUSE_ALERTS_TO": "office@operator.example"}).MailOperator("node-f:behind", "s", "b") {
		t.Error("MailOperator = true without a mailer")
	}

	var smtp smtpCatcher
	port := smtp.start(t)
	h := host(map[string]string{
		"SITEBIN_FORMS_SMTP_HOST": "127.0.0.1", "SITEBIN_FORMS_SMTP_PORT": strconv.Itoa(port),
		"SITEBIN_FORMS_SMTP_FROM": "noreply@sitebin.example", "SITEBIN_ABUSE_ALERTS_TO": "office@operator.example",
	})
	if !h.MailOperator("node-f:behind", "node-f is more than 5 minutes behind the writer", "Applied: 3.120\n") {
		t.Fatal("MailOperator = false with a mailer and a recipient")
	}
	deadline := time.Now().Add(30 * time.Second)
	for len(smtp.taken()) == 0 {
		if time.Now().After(deadline) {
			t.Fatal("no mail reached the server within 30 s")
		}
		time.Sleep(10 * time.Millisecond)
	}
	msgs := smtp.taken()
	if len(msgs) != 1 || !strings.Contains(msgs[0], "Subject: [sitebin cluster] node-f is more than 5 minutes behind the writer") ||
		!strings.Contains(msgs[0], "office@operator.example") {
		t.Errorf("the server took %d mail(s):\n%s", len(msgs), strings.Join(msgs, "\n----\n"))
	}
}

// The hosts the core reaches by its configuration (ext.OutboundHosts).
func TestExtHostNamesOutboundHosts(t *testing.T) {
	var none ext.OutboundHosts = extHost{}
	if got := none.OutboundHosts(); len(got) != 0 {
		t.Errorf("nothing configured: %v", got)
	}
	h := extHost{cfg: config.Config{ACMECA: "https://ca:9000/acme", FormsSMTP: &config.FormsSMTP{Host: "form-mailer"}}}
	if got := h.OutboundHosts(); !slices.Equal(got, []string{"https://ca:9000/acme", "form-mailer"}) {
		t.Errorf("hosts = %v", got)
	}
}
