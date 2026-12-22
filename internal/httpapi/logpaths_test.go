package httpapi

import (
	"regexp"
	"testing"
)

// pathNames are the wildcards of the public routes. Each names something: a
// site, a file, a domain, a commit. None is a credential.
var pathNames = map[string]bool{
	"editID": true, "path": true, "domain": true, "action": true, "service": true,
	"snapshot": true, "key": true, "sha": true, "repo": true,
}

// Caddy's log and Sitebin's own request log keep a request's path and leave
// out its query and its headers. So a token travels in one of those, never
// in a path: a new wildcard is looked at here before it is logged for good.
func TestNoPublicRouteTakesASecretInItsPath(t *testing.T) {
	for pattern := range publicRoutes {
		for _, m := range regexp.MustCompile(`\{(\w+)(?:\.\.\.)?\}`).FindAllStringSubmatch(pattern, -1) {
			if !pathNames[m[1]] {
				t.Errorf("%s: is {%s} a secret? The logs keep paths: send a secret in a header or the query, and add a harmless name to pathNames", pattern, m[1])
			}
		}
	}
}
