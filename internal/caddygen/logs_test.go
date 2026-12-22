package caddygen

import (
	"strings"
	"testing"
)

// logOptions is the one log Caddy has, in every configuration.
const logOptions = `	log {
		format filter {
			request>uri regexp [?].* ?REDACTED
			uri regexp [?].* ?REDACTED
			request>headers delete
			resp_headers delete
			headers delete
		}
	}
`

// Caddy hides the values of four headers in its logs, and no others: an edit
// password in X-Edit-Password, a payment provider's signature, a container
// app's own API key and every token in a query went into the container log in
// clear with a request that was aborted. So every Caddyfile has the same one
// log, whose encoder drops all headers and every query; which headers carry a
// secret is never a list somebody has to keep. A second log, or a site's
// own, would have an encoder of its own.
//
// caddy/sitebinstorage's TestLogsHoldNoSecret runs Caddy's own encoder with
// these options.
func TestEveryCaddyfileLogsNoHeadersAndNoQuery(t *testing.T) {
	for _, row := range goldenRows {
		out := generated(t, row)
		global, _, _ := strings.Cut(out, "\n}\n")
		if !strings.Contains(global+"\n", logOptions) {
			t.Errorf("%s: the global options are without the log that drops headers and queries:\n%s", row.name, global)
		}
		// Any directive or option that starts a log or adds to one: log,
		// log_credentials, log_append, log_name.
		if logs := trimmedWithPrefix(strings.Split(out, "\n"), "log"); len(logs) != 1 {
			t.Errorf("%s: %d log lines, want the one global log: %q", row.name, len(logs), logs)
		}
	}
}
