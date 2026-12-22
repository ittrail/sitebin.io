//go:build ee

package ee

import (
	"regexp"
	"testing"
)

// accountPathNames are the wildcards of the account routes. Each names
// something: a site, an account, a token's id, an offer, a zone. None is a
// credential.
var accountPathNames = map[string]bool{
	"id": true, "gid": true, "ref": true, "name": true, "zone": true, "file": true, "provider": true, "view": true,
}

// Caddy's log and Sitebin's own request log keep a request's path and leave
// out its query and its headers. So a token travels in one of those, never
// in a path: a new wildcard is looked at here before it is logged for good.
func TestNoAccountRouteTakesASecretInItsPath(t *testing.T) {
	p, _, _ := setupAccounts(t)
	routes := p.PublicRoutes()
	if len(routes) < 40 {
		t.Fatalf("%d account routes: accounts are not on", len(routes))
	}
	for pattern := range routes {
		for _, m := range regexp.MustCompile(`\{(\w+)(?:\.\.\.)?\}`).FindAllStringSubmatch(pattern, -1) {
			if !accountPathNames[m[1]] {
				t.Errorf("%s: is {%s} a secret? The logs keep paths: send a secret in a header or the query, and add a harmless name to accountPathNames", pattern, m[1])
			}
		}
	}
}
