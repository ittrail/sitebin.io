//go:build ee

package ee

import (
	"os"
	"slices"
	"testing"

	"github.com/ittrail/sitebin.io/ee/account"
	"github.com/ittrail/sitebin.io/ee/eeconfig"
	"github.com/ittrail/sitebin.io/internal/ext"
)

func TestContainersOffByDefault(t *testing.T) {
	p := setupTiers(t)
	if p.Containers() != nil {
		t.Fatal("the runtime is on without SITEBIN_CONTAINERS")
	}
	var _ ext.ContainerProvider = p
}

// The cap is the account's current tier's max_containers, resolved strictly:
// the runtime starts and stops projects on the answer.
func TestContainerCapFollowsTheTier(t *testing.T) {
	t.Setenv("SITEBIN_TIERS", `[{"id":"free","max_sites":1},{"id":"pro","max_sites":50,"max_containers":3}]`)
	t.Setenv("SITEBIN_ACCOUNT_MODE", "tiers")
	t.Setenv("SITEBIN_DEFAULT_TIER", "free")
	p := newProvider()
	if err := initT(t, p, &fakeHost{dir: t.TempDir(), sites: &fakeSites{infos: map[string]ext.SiteInfo{}}}); err != nil {
		t.Fatal(err)
	}
	acc, err := p.local.Signup("c@example.com", "password123", "free")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := p.containerCap(acc.ID); err != nil || n != 0 {
		t.Errorf("free: %d, %v", n, err)
	}
	p.accounts.Update(acc, func(a *account.Account) error { a.Tier = "pro"; return nil })
	if n, err := p.containerCap(acc.ID); err != nil || n != 3 {
		t.Errorf("pro: %d, %v", n, err)
	}
	p.accounts.Update(acc, func(a *account.Account) error { a.Tier = "gone"; return nil })
	if _, err := p.containerCap(acc.ID); err == nil {
		t.Error("an account on an unknown tier got an answer")
	}
	if n, err := p.containerCap("nobody"); err != nil || n != 0 {
		t.Errorf("unknown account: %d, %v", n, err)
	}
}

// outboundHost is a host that names hosts of the core's own.
type outboundHost struct {
	*fakeHost
	hosts []string
}

func (h outboundHost) OutboundHosts() []string { return h.hosts }

// The runtime is told every host Sitebin reaches by its configuration: no
// project may take one of their names on a network Sitebin is on.
func TestContainerConfigNamesTheConfiguredHosts(t *testing.T) {
	t.Setenv("SITEBIN_LICENSE_URL", "http://licences:8080/renew")
	proxies := map[string]string{"HTTP_PROXY": "http://proxy:3128", "HTTPS_PROXY": "proxy-tls:3128", "http_proxy": "http://proxy-2:3128", "https_proxy": "http://proxy-3:3128"}
	for name, v := range proxies {
		t.Setenv(name, v)
	}
	p := &provider{cfg: eeconfig.Config{
		Containers:        &eeconfig.ContainersConfig{DockerHost: "tcp://docker-proxy:2375"},
		SMTP:              &eeconfig.SMTPConfig{Host: "mailer"},
		PayGate:           &eeconfig.PayGateConfig{URL: "http://billing:3000"},
		StackRegistration: &eeconfig.StackConfig{URL: "http://platform:3000"},
		OIDC:              &eeconfig.GenericOIDC{Issuer: "http://login:8080/realms/x", DiscoveryURL: "http://gate:8080"},
	}, host: outboundHost{&fakeHost{mcpIssuer: "http://login-mcp:8080"}, []string{"form-mailer", "https://ca:9000/acme"}}}
	got := p.containerConfig().Hosts()
	for _, want := range []string{"mailer", "http://billing:3000", "http://platform:3000", "http://login:8080/realms/x",
		"http://gate:8080", "http://login-mcp:8080", "http://licences:8080/renew", "form-mailer", "https://ca:9000/acme", os.Getenv("HTTP_PROXY"), os.Getenv("HTTPS_PROXY"),
		os.Getenv("http_proxy"), os.Getenv("https_proxy")} {
		if !slices.Contains(got, want) {
			t.Errorf("%s is missing in %v", want, got)
		}
	}
	// A host that names none, and nothing configured: nothing to name.
	t.Setenv("SITEBIN_LICENSE_URL", "")
	for name := range proxies {
		t.Setenv(name, "")
	}
	bare := &provider{cfg: eeconfig.Config{Containers: &eeconfig.ContainersConfig{}}, host: &fakeHost{}}
	if got := slices.DeleteFunc(bare.containerConfig().Hosts(), func(h string) bool { return h == "" }); len(got) != 0 {
		t.Errorf("a bare instance names %v", got)
	}
}
