//go:build ee

// Package edge is test support for in-process clusters: a Go stand-in for
// the Caddy in front of a cluster node, and the PROXY-reading listener of a
// writer's loopback intake port.
//
// Edge routes a visitor's request the way caddygen's cluster Caddyfile does,
// reduced to what cluster serving changes: the base domain with its path views,
// the view apex, the view subdomains and the custom-domain catch-all, each
// with forward_auth, the cluster's @forward route before any security
// header, the security headers by trust state, the upstreams, the file
// server and the not-found handling.
//
// Its values are read from caddygen's output, never restated: the header
// lines, the HSTS values, the marker names, the hidden names, the headers
// every route strips first and those each copies from authz, the backend's
// upstream, and whether the intake tells an app https. Its structure is
// hand-coded: the route order (@forward before the security headers, the
// strip and the backend route on the catch-all), which header each proxy
// removes or adds (X-Sitebin-Peer, X-Forwarded-Prefix), where HSTS is set,
// the merging of an upstream's headers. That structure mirrors the cluster
// goldens (internal/caddygen/testdata/cluster*.caddyfile), which pin the
// Caddyfile itself; a change there is not followed here by itself.
//
// Known departures from Caddy, none of which a current test depends on:
//
//   - No encode (zstd, gzip): no answer is compressed. No test request
//     sends Accept-Encoding, and no hop adds one (the Forwarder's client
//     and the Intake's transport turn Go's transparent compression off), so
//     every answer is identity-encoded on both nodes alike. A compressed
//     answer through two Caddys is left to a real-Caddy e2e.
//   - The file server sets no ETag and names a type by Go's mime table;
//     both nodes run the same code, so a comparison of their answers is
//     unaffected.
//   - No Via or Server header handling, no HTTP/3, no Alt-Svc.
//
// e2e/cluster.ps1 proves the routing on the real Caddy.
package edge
