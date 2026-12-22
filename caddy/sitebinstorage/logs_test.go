package sitebinstorage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/caddyserver/caddy/v2/caddyconfig/httpcaddyfile"
	"github.com/caddyserver/caddy/v2/modules/caddyhttp"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// secret is in every value below that must never reach a log.
const secret = "made-up-secret"

// secretHeaders are the headers that carry one: Sitebin's own, those of the
// services that call it, the URLs a header repeats, and last a header no
// list knows, as a container's app has them.
var secretHeaders = map[string]string{
	"X-Edit-Password":     secret,
	"Authorization":       "Bearer sbp_" + secret,
	"Proxy-Authorization": "Basic " + secret,
	"Cookie":              "sitebin_view=" + secret,
	"Set-Cookie":          "sitebin_session=" + secret + "; Path=/",
	"X-Sitebin-Peer":      secret,
	"X-Signature":         "sha256=" + secret,
	"Stripe-Signature":    "t=1,v1=" + secret,
	"Paddle-Signature":    "ts=1;h1=" + secret,
	"X-Forwarded-Uri":     "/forms/confirm?t=" + secret,
	"Referer":             "https://sitebin.example/account/reset?token=" + secret,
	"Location":            "https://sitebin.example/account/auth/oidc/callback?code=" + secret,
	"X-Api-Key-Of-An-App": secret,
}

// adaptedLogs is the logging half of the golden called name, adapted.
func adaptedLogs(t *testing.T, dir, name string) (logs map[string]json.RawMessage, whole string) {
	t.Helper()
	path := filepath.Join(dir, name+".caddyfile")
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("the golden: %v", err)
	}
	out, _, err := caddyfile.Adapter{ServerType: httpcaddyfile.ServerType{}}.Adapt(body, map[string]any{"filename": path})
	if err != nil {
		t.Fatalf("Caddy refuses %s: %v", name, err)
	}
	var cfg struct {
		Logging struct {
			Logs map[string]json.RawMessage `json:"logs"`
		} `json:"logging"`
	}
	if err := json.Unmarshal(out, &cfg); err != nil {
		t.Fatal(err)
	}
	return cfg.Logging.Logs, string(out)
}

// logTo is a logger that writes to buf with the encoder of raw, a log of an
// adapted configuration, loaded as Caddy loads it.
func logTo(t *testing.T, buf *bytes.Buffer, raw json.RawMessage) *zap.Logger {
	t.Helper()
	var log struct {
		EncoderRaw json.RawMessage `json:"encoder" caddy:"namespace=caddy.logging.encoders inline_key=format"`
	}
	if err := json.Unmarshal(raw, &log); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := caddy.NewContext(caddy.Context{Context: context.Background()})
	t.Cleanup(cancel)
	mod, err := ctx.LoadModule(&log, "EncoderRaw")
	if err != nil {
		t.Fatalf("Caddy refuses the log's encoder: %v", err)
	}
	return zap.New(zapcore.NewCore(mod.(zapcore.Encoder), zapcore.AddSync(buf), zapcore.DebugLevel))
}

// writeLikeCaddy writes one line for every way Caddy logs a request or
// headers with the handlers Sitebin's Caddyfile uses (requestLogs), with
// Caddy's own marshalers and the headers Caddy would hide shown.
func writeLikeCaddy(l *zap.Logger) (lines int) {
	r := httptest.NewRequest(http.MethodGet, "/api/sites/an-edit-id/download?ticket=sbd_"+secret, nil)
	r.Host = "sitebin.example"
	h := http.Header{}
	for k, v := range secretHeaders {
		h.Set(k, v)
	}
	r.Header = h
	r = r.WithContext(context.WithValue(r.Context(), caddyhttp.VarsCtxKey, map[string]any{caddyhttp.ClientIPVarKey: "192.0.2.7"}))
	request := zap.Object("request", caddyhttp.LoggableHTTPRequest{Request: r, ShouldLogCredentials: true})
	headers := caddyhttp.LoggableHTTPHeader{Header: h, ShouldLogCredentials: true}

	proxy := l.Named("http.handlers.reverse_proxy").With(zap.String("upstream", "127.0.0.1:8080"), request)
	proxy.Warn("aborting with incomplete response", zap.Error(errors.New("writing: broken pipe")))
	proxy.Debug("upstream roundtrip", zap.Object("headers", headers), zap.Int("status", 200))
	l.Named("http.log.error").Error("dial tcp: connection refused", request, zap.Int("status", 502))
	l.Named("http.log.access").Info("handled request", request, zap.Int("status", 200), zap.Object("resp_headers", headers))
	l.Named("http.handlers.rewrite").Debug("rewrote request", request, zap.String("method", r.Method), zap.String("uri", r.RequestURI))
	return 5
}

// No line of Caddy's holds a secret, whichever logger writes it and at
// whatever level: Caddy's own encoder, set up by a generated Caddyfile,
// writes lines like Caddy's with a secret in every header and in the query,
// and none of them comes out. What tells the request apart does.
//
// The module's own tests are the one place in this repository that has
// Caddy's code; caddygen's TestEveryCaddyfileLogsNoHeadersAndNoQuery holds
// every other generated Caddyfile to the same log.
func TestLogsHoldNoSecret(t *testing.T) {
	dir := goldens(t)
	if dir == "" {
		t.Skipf("the module was copied alone: no ../../internal/caddygen and no %s", goldensEnv)
	}
	for _, row := range adaptedRows {
		t.Run(row.name, func(t *testing.T) {
			logs, _ := adaptedLogs(t, dir, row.name)
			if names := slices.Sorted(maps.Keys(logs)); !slices.Equal(names, []string{"default"}) {
				t.Fatalf("the logs are %v, want the default one alone: another has an encoder of its own", names)
			}
			var buf bytes.Buffer
			want := writeLikeCaddy(logTo(t, &buf, logs["default"]))
			out := strings.TrimSpace(buf.String())
			lines := strings.Split(out, "\n")
			if len(lines) != want {
				t.Fatalf("%d lines, want %d:\n%s", len(lines), want, out)
			}
			for _, l := range lines {
				if strings.Contains(l, secret) {
					t.Errorf("a secret in the log: %s", l)
				}
				for _, kept := range []string{`"level":`, `"logger":"http.`, `"msg":`, `"method":"GET"`, `"host":"sitebin.example"`,
					`"uri":"/api/sites/an-edit-id/download?REDACTED"`, `"remote_ip":`, `"client_ip":"192.0.2.7"`} {
					if !strings.Contains(l, kept) {
						t.Errorf("the log no longer says %s: %s", kept, l)
					}
				}
			}
			for _, kept := range []string{`"upstream":"127.0.0.1:8080"`, `"error":"writing: broken pipe"`, `"status":502`} {
				if !strings.Contains(out, kept) {
					t.Errorf("no line says %s:\n%s", kept, out)
				}
			}
		})
	}

	// The same lines without Sitebin's log: every header is there, or the
	// test above would prove nothing.
	var buf bytes.Buffer
	writeLikeCaddy(logTo(t, &buf, json.RawMessage(`{"encoder":{"format":"json"}}`)))
	for h := range secretHeaders {
		if !strings.Contains(buf.String(), `"`+http.CanonicalHeaderKey(h)+`":[`) {
			t.Errorf("Caddy's plain log is without %s, so its absence above says nothing", h)
		}
	}
}

// requestLogs are all the places in Caddy's source that log a request or
// headers, and what keeps Sitebin's Caddy from logging a secret there: the
// field its log drops, or that the Caddyfile never reaches it.
var requestLogs = map[string]string{
	`modules/caddyhttp/marshalers.go: enc.AddObject("headers", internal.LoggableHTTPHeader{`:                  "request>headers",
	`modules/caddyhttp/server.go: loggableReq := zap.Object("request", LoggableHTTPRequest{`:                  "request>headers",
	`modules/caddyhttp/server.go: zap.Object("resp_headers", LoggableHTTPHeader{`:                             "resp_headers",
	`modules/caddyhttp/reverseproxy/reverseproxy.go: zap.Object("request", caddyhttp.LoggableHTTPRequest{`:    "request>headers",
	`modules/caddyhttp/reverseproxy/reverseproxy.go: zap.Object("headers", caddyhttp.LoggableHTTPHeader{`:     "headers",
	`modules/caddyhttp/rewrite/rewrite.go: zap.Object("request", caddyhttp.LoggableHTTPRequest{Request: r}),`: "request>headers",
	`modules/caddyhttp/reverseproxy/fastcgi/fastcgi.go: loggableReq := caddyhttp.LoggableHTTPRequest{`:        "no fastcgi",
	`modules/caddyhttp/push/handler.go: zap.Object("push_headers", caddyhttp.LoggableHTTPHeader{`:             "no push",
	`admin.go: zap.Object("headers", internal.LoggableHTTPHeader{Header: r.Header}),`:                         "no admin API",
}

// Caddy logs requests and headers in the places requestLogs knows, and no
// others: a new one after an upgrade may name its field differently, which
// the log's options would let through.
func TestCaddyLogsRequestsOnlyWhereKnown(t *testing.T) {
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/caddyserver/caddy/v2").Output()
	if err != nil {
		t.Fatalf("where Caddy's source is: %v", err)
	}
	root := strings.TrimSpace(string(out))
	seen := map[string]bool{}
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		for _, l := range strings.Split(string(src), "\n") {
			if l = strings.TrimSpace(l); strings.Contains(l, "LoggableHTTPRequest{") || strings.Contains(l, "LoggableHTTPHeader{") {
				seen[filepath.ToSlash(rel)+": "+l] = true
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for place := range seen {
		if requestLogs[place] == "" {
			t.Errorf("Caddy logs a request or headers in a place requestLogs does not know; name the field, and make caddygen's writeLog drop it: %s", place)
		}
	}
	for place := range requestLogs {
		if !seen[place] {
			t.Errorf("requestLogs names a place Caddy no longer has: %s", place)
		}
	}

	dir := goldens(t)
	if dir == "" {
		t.Skipf("the module was copied alone: no ../../internal/caddygen and no %s", goldensEnv)
	}
	for _, row := range adaptedRows {
		logs, whole := adaptedLogs(t, dir, row.name)
		var log struct {
			Encoder struct {
				Fields map[string]struct {
					Filter string `json:"filter"`
				} `json:"fields"`
			} `json:"encoder"`
		}
		if err := json.Unmarshal(logs["default"], &log); err != nil {
			t.Fatal(err)
		}
		for place, why := range requestLogs {
			switch why {
			case "no fastcgi", "no push":
				if name := strings.TrimPrefix(why, "no "); strings.Contains(whole, `"`+name+`"`) {
					t.Errorf("%s uses %s, whose log fields nothing drops: %s", row.name, name, place)
				}
			case "no admin API":
				if !strings.Contains(whole, `"admin":{"disabled":true}`) {
					t.Errorf("%s has an admin API: %s", row.name, place)
				}
			default:
				if log.Encoder.Fields[why].Filter != "delete" {
					t.Errorf("%s: the log does not drop %s: %s", row.name, why, place)
				}
			}
		}
	}
}
