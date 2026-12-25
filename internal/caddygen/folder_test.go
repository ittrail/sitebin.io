package caddygen

import (
	"slices"
	"strings"
	"testing"
)

// authzFolder is the root of every content route: the folder authz named.
const authzFolder = "root * /data/sites/{http.request.header.X-Sitebin-Site}/files"

// contentRouteBodies are the lines of every content route of out (a
// generated address's, a custom domain's, and the intake's copies), and of
// every path view's.
func contentRouteBodies(out string) (content, views [][]string) {
	lines := strings.Split(out, "\n")
	for i := 1; i < len(lines); i++ {
		if lines[i] != "\t\troute {" {
			continue
		}
		if lines[i-1] == "\thandle @view {" {
			views = append(views, innerLines(lines, i))
		} else {
			content = append(content, innerLines(lines, i))
		}
	}
	return content, views
}

// onlyLine is where the one line of body starts with prefix, trimmed.
func onlyLine(t *testing.T, name string, body []string, prefix string) int {
	t.Helper()
	at := -1
	for i, l := range body {
		if !strings.HasPrefix(strings.TrimSpace(l), prefix) {
			continue
		}
		if at >= 0 {
			t.Errorf("%s: %q twice in\n%s", name, prefix, strings.Join(body, "\n"))
		}
		at = i
	}
	if at < 0 {
		t.Fatalf("%s: no %q in\n%s", name, prefix, strings.Join(body, "\n"))
	}
	return at
}

// copiedHeaders are the headers of the one copy_headers line of body.
func copiedHeaders(t *testing.T, name string, body []string) []string {
	t.Helper()
	i := onlyLine(t, name, body, "copy_headers ")
	return strings.Fields(strings.TrimSpace(body[i]))[1:]
}

// The folder a request is served from is authz's answer on every host, never
// a part of the host's name: a client's copy of the header is removed, the
// gate is asked, its answer is copied, and only then is the root set. A path
// view is the exception, and there the gate is asked about the very id the
// root names.
func TestTheFolderIsAuthzsAnswerOnEveryHost(t *testing.T) {
	rows := append(slices.Clone(goldenRows), goldenRow{name: "a deep base domain", env: map[string]string{
		"SITEBIN_BASE_DOMAIN": "bin.apps.internal.example.com",
		"SITEBIN_HTTP_ONLY":   "true",
	}})
	for _, row := range rows {
		out := generated(t, row)
		if strings.Contains(out, "{labels.") || strings.Contains(out, "host.labels") {
			t.Errorf("%s: a folder comes from the host's name", row.name)
		}
		content, views := contentRouteBodies(out)
		// The custom domains', and the generated addresses' where there are any.
		want := 1
		if row.env["SITEBIN_VIEW_ACCESS"] != "path" {
			want++
		}
		if row.extra.Cluster {
			want *= 2 // the intake's
		}
		if len(content) != want {
			t.Errorf("%s: %d content routes, want %d", row.name, len(content), want)
		}
		for _, body := range content {
			strip := onlyLine(t, row.name, body, "request_header -X-Sitebin-Site")
			gate := onlyLine(t, row.name, body, "forward_auth ")
			root := onlyLine(t, row.name, body, "root ")
			if got := strings.TrimSpace(body[root]); got != authzFolder {
				t.Errorf("%s: %q, want %q", row.name, got, authzFolder)
			}
			if !(strip < gate && gate < root) {
				t.Errorf("%s: strip at %d, gate at %d, root at %d, want that order", row.name, strip, gate, root)
			}
			if !slices.Contains(copiedHeaders(t, row.name, body), siteHeader) {
				t.Errorf("%s: authz's %s is not copied", row.name, siteHeader)
			}
		}
		for _, body := range views {
			if !hasLine(body, "header_up X-Sitebin-View {re.view.1}") || !hasLine(body, "root * /data/sites/{re.view.1}/files") {
				t.Errorf("%s: a path view's gate and its folder are not the same id:\n%s", row.name, strings.Join(body, "\n"))
			}
		}
	}
}

// Where authz names the address a page is a version of, every content route
// sends it as the page's canonical address, on a 2xx only: a client's copy is
// removed before the gate, and the header is set before the file is served. A
// path view names none.
func TestEveryContentRouteSendsAuthzsCanonicalAddress(t *testing.T) {
	const matcher = "@canonical header X-Sitebin-Canonical *"
	for _, row := range goldenRows {
		content, views := contentRouteBodies(generated(t, row))
		for _, body := range content {
			strip := onlyLine(t, row.name, body, "request_header -X-Sitebin-Canonical")
			gate := onlyLine(t, row.name, body, "forward_auth ")
			set := onlyLine(t, row.name, body, "header @canonical {")
			files := onlyLine(t, row.name, body, "@spa file ")
			if !(strip < gate && gate < set && set < files) {
				t.Errorf("%s: strip at %d, gate at %d, header at %d, files at %d, want that order", row.name, strip, gate, set, files)
			}
			if strings.TrimSpace(body[set-1]) != matcher {
				t.Errorf("%s: the header is set by %q, want %q", row.name, body[set-1], matcher)
			}
			if !slices.Contains(copiedHeaders(t, row.name, body), "X-Sitebin-Canonical") {
				t.Errorf("%s: authz's X-Sitebin-Canonical is not copied", row.name)
			}
			var got []string
			for _, l := range innerLines(body, set) {
				got = append(got, strings.TrimSpace(l))
			}
			want := []string{`Link "<{http.request.header.X-Sitebin-Canonical}>; rel=\"canonical\""`, "match {", "status 2xx", "}"}
			if !slices.Equal(got, want) {
				t.Errorf("%s: the header block is\n%s\nwant\n%s", row.name, strings.Join(got, "\n"), strings.Join(want, "\n"))
			}
		}
		for _, body := range views {
			onlyLine(t, row.name, body, "request_header -X-Sitebin-Canonical")
			if slices.Contains(copiedHeaders(t, row.name, body), "X-Sitebin-Canonical") || strings.Contains(strings.Join(body, "\n"), "Link") {
				t.Errorf("%s: a path view names a canonical address:\n%s", row.name, strings.Join(body, "\n"))
			}
		}
	}
}
