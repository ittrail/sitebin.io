package main

import (
	"bytes"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/ittrail/sitebin.io/internal/config"
)

func TestStartupSaysWhatFormWebhooksReach(t *testing.T) {
	addr := func(cidr string) net.Addr {
		ip, n, err := net.ParseCIDR(cidr)
		if err != nil {
			t.Fatal(err)
		}
		return &net.IPNet{IP: ip, Mask: n.Mask}
	}
	private := []net.Addr{addr("127.0.0.1/8"), addr("192.168.1.10/24"), addr("::1/128"), addr("fe80::1/64")}
	smtp := &config.FormsSMTP{Host: "smtp.example.com"}
	block := []netip.Prefix{netip.MustParsePrefix("192.31.196.0/24"), netip.MustParsePrefix("2620:4f:8000::/48")}
	for name, c := range map[string]struct {
		cfg     config.Config
		environ []string
		own     []net.Addr
		want    []string
		not     string
	}{
		"on": {config.Config{FormsSMTP: smtp, FormsWebhooks: true}, nil, private,
			[]string{`msg="form webhooks" state=on closed="private and reserved ranges"`}, "own_networks_open"},
		"on with ranges": {config.Config{FormsSMTP: smtp, FormsWebhooks: true, FormsWebhookBlock: block}, nil,
			append(private, addr("192.31.196.10/24"), addr("2620:4f:8000::10/64")),
			[]string{`closed="private and reserved ranges, 192.31.196.0/24, 2620:4f:8000::/48"`}, "own_networks_open"},
		// A network that uses public addresses inside, as every IPv6 one does.
		"own networks open": {config.Config{FormsSMTP: smtp, FormsWebhooks: true}, nil,
			append(private, addr("192.31.196.10/24"), addr("2620:4f:8000::10/64"), addr("2620:4f:8000::11/64"), addr("192.52.193.7/32")),
			[]string{`own_networks_open="192.31.196.0/24, 2620:4f:8000::/64"`}, "192.52.193.7"},
		"switched off": {config.Config{FormsSMTP: smtp, FormsWebhookBlock: block}, nil, private,
			[]string{"state=off", "SITEBIN_FORMS_WEBHOOKS"}, "closed="},
		"no forms": {config.Config{FormsWebhooks: true}, nil, private,
			[]string{"state=off", "SITEBIN_FORMS_SMTP_HOST"}, "closed="},
		"misspelt": {config.Config{FormsSMTP: smtp, FormsWebhooks: true}, []string{"SITEBIN_FORMS_WEBHOOKS_BLOCK=192.31.196.0/24"}, private,
			[]string{"level=WARN", "SITEBIN_FORMS_WEBHOOKS_BLOCK", "SITEBIN_FORMS_WEBHOOK_BLOCK"}, ""},
	} {
		var log bytes.Buffer
		logFormWebhooks(slog.New(slog.NewTextHandler(&log, nil)), c.cfg, c.environ, c.own)
		for _, w := range c.want {
			if !strings.Contains(log.String(), w) {
				t.Errorf("%s: the log lacks %q:\n%s", name, w, &log)
			}
		}
		if c.not != "" && strings.Contains(log.String(), c.not) {
			t.Errorf("%s: the log holds %q:\n%s", name, c.not, &log)
		}
		if n := strings.Count(log.String(), "form webhooks"); n != 1 {
			t.Errorf("%s: %d lines about the state, want one", name, n)
		}
	}
}
