package caddygen

import (
	"strings"
	"testing"
)

const robotsHeader = `X-Robots-Tag "noindex, nofollow"`

// An untrusted site stays out of search engines on the addresses Sitebin
// generates, and its links count for nothing: link and keyword spam is what
// throw-away sites are made for, and a generated address is nobody's name. A
// trusted site is its owner's business, and so is a custom domain.
func TestUntrustedSitesAreNotIndexedOnGeneratedAddresses(t *testing.T) {
	out := Generate(mustLoad(t, map[string]string{
		"SITEBIN_BASE_DOMAIN": "sitebin.example",
		"SITEBIN_HTTP_ONLY":   "true",
		"SITEBIN_VIEW_ACCESS": "both",
	}))
	for _, b := range append(headerBlocks(out, "trusted"), headerBlocks(out, "trustedapp")...) {
		if strings.Contains(b, "X-Robots-Tag") {
			t.Errorf("a trusted site is kept out of the index:\n%s", b)
		}
	}
	blocks := headerBlocks(siteBlock(t, out, "http://*.sitebin.example"), "untrusted")
	if len(blocks) != 1 || !strings.Contains(blocks[0], robotsHeader) {
		t.Errorf("the generated subdomain lacks %s: %q", robotsHeader, blocks)
	}
	blocks = headerBlocks(siteBlock(t, out, "http://sitebin.example"), "untrusted")
	if len(blocks) != 1 || !strings.Contains(blocks[0], robotsHeader) {
		t.Errorf("the path view lacks %s: %q", robotsHeader, blocks)
	}
	blocks = headerBlocks(siteBlock(t, out, "http://:80"), "untrusted")
	if len(blocks) != 1 || strings.Contains(blocks[0], "X-Robots-Tag") {
		t.Errorf("a custom domain is kept out of the index: %q", blocks)
	}
}
