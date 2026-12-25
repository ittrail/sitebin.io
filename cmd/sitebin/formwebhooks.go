package main

import (
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strings"

	"github.com/ittrail/sitebin.io/internal/config"
	"github.com/ittrail/sitebin.io/internal/netguard"
)

// logFormWebhooks says at every start whether forms may post to webhooks and
// which addresses those cannot reach: a range that is missing or misspelt
// shows nowhere else. own are the addresses of this machine's interfaces.
func logFormWebhooks(log *slog.Logger, cfg config.Config, environ []string, own []net.Addr) {
	for _, name := range config.UnknownFormWebhookVars(environ) {
		log.Warn("unknown variable, ignored: the ones for webhooks are SITEBIN_FORMS_WEBHOOKS and SITEBIN_FORMS_WEBHOOK_BLOCK", "name", name)
	}
	switch {
	case cfg.FormsSMTP == nil:
		log.Info("form webhooks", "state", "off", "reason", "forms are off: SITEBIN_FORMS_SMTP_HOST is not set")
		return
	case !cfg.FormsWebhooks:
		log.Info("form webhooks", "state", "off", "reason", "switched off with SITEBIN_FORMS_WEBHOOKS")
		return
	}
	args := []any{"state", "on", "closed", strings.Join(append([]string{"private and reserved ranges"}, names(cfg.FormsWebhookBlock)...), ", ")}
	if open := openNetworks(netguard.New(cfg.FormsWebhookBlock), own); len(open) > 0 {
		args = append(args, "own_networks_open", strings.Join(names(open), ", "))
	}
	log.Info("form webhooks", args...)
}

// openNetworks are the networks this machine is in that a webhook may reach.
// They are shown and not closed: a server's public network belongs to its
// provider's other customers too, whose endpoints are as public as any. Only
// the operator knows whether such a network is an internal one.
func openNetworks(g *netguard.Guard, own []net.Addr) []netip.Prefix {
	var out []netip.Prefix
	for _, a := range own {
		p, err := netip.ParsePrefix(a.String())
		if err != nil || p.IsSingleIP() || !g.Allows(p.Addr()) {
			continue
		}
		if p = p.Masked(); !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

func names(ps []netip.Prefix) []string {
	out := make([]string, len(ps))
	for i, p := range ps {
		out[i] = p.String()
	}
	return out
}
