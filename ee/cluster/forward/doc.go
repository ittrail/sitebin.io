// Package forward carries a visitor's request from a follower to the
// cluster's writer, and the writer's answer back.
//
// The Forwarder is the follower's half, behind ext.ClusterRouter: the core
// hands it what its route table calls the writer's, and it relays the
// request over the cluster link to the writer's Path.
//
// The Intake is the writer's half, at Path behind the peer gate: it hands
// the request to the writer's own Caddy on its loopback intake port, plain
// HTTP, on a connection of its own that opens with a PROXY v2
// header naming the visitor, so Caddy and the
// backend see the visitor's address as on a single instance.
//
// The Forwarder's rules:
//
//   - The writer trusts only what the follower vouches for. Every proxy
//     header a client could have chosen (X-Forwarded-*, Forwarded,
//     X-Real-Ip), every header Caddy and authz exchange (X-Sitebin-Upstream,
//     -Site, -Strip, -Mount, -Cache, -NotFound, -Type, -Canonical, -View,
//     -Peer, -Client-IP)
//     and every Sitebin-* header is removed, in any spelling; then the
//     follower adds the visitor's address, Host and request target as it
//     knows them (ClientIPHeader, HostHeader, URIHeader). Every other header
//     goes on as the visitor sent it, the session's and the UI's included.
//   - Only an answer the writer's intake relayed is the writer's: it carries
//     ForwardedHeader. Anything else (a refusal of the peer gate or of the
//     intake, a node that is not the writer) means the writer did not
//     answer. The mark, the cluster protocol header, Alt-Svc and HSTS are
//     removed from every answer, an informational one included: the
//     follower's own edge sets the last two, and each must reach the
//     visitor exactly once.
//   - ext.ErrWriterUnreachable only while nothing but an informational 1xx
//     was written, so the core can still answer its gate's 503. A failure
//     after the final header, a body byte or a protocol switch aborts the
//     response (http.ErrAbortHandler), whoever runs the handler: a short
//     answer is never finished as if it were whole.
//   - A 101 lifts the visitor connection's read and write deadlines before
//     the switch, so a long-lived upgrade outlives
//     the listener's timeouts.
//   - Logs carry the error only, and never text the visitor chose: no
//     header, method, address or request target. Each kind of failure has
//     its own message, and a visitor who left is Debug, not the writer's
//     failure.
//
// The Intake's rules:
//
//   - Only the writer of the moment answers a forward, and a writer handing
//     over to the next, whose writer gate holds it as a local write until
//     the target is ready (otherwise 409 NOT_WRITER); and only a forward
//     whose three headers are each there once and valid,
//     and never a CONNECT (400 BAD_REQUEST); neither dials Caddy.
//   - The request goes to Caddy as the visitor sent it: its Host, its
//     request target byte-exact, its own Accept-Encoding or none. The
//     forward's headers and every X-Forwarded-* header are removed (Caddy
//     sets its own from the PROXY header), and the peer token is added.
//   - Caddy's answer is the answer, with exactly one ForwardedHeader and
//     one protocol header, set on the answer itself: Go's proxy clears what
//     was set before it ran whenever it relays a 1xx. A
//     relayed 1xx carries neither. Caddy not answering is 502
//     CADDY_UNREACHABLE, without the mark.
//   - A forward is not held to the cluster listener's whole-request read
//     timeout, and a 101 lifts both deadlines before the switch.
//   - A short answer is never finished as if it were whole, and logs carry
//     no text the visitor chose, as for the Forwarder.
//
// It imports internal/ext, wire and the standard library, never package
// cluster or repl.
//
// Real implementation is under the `ee` build tag; doc.go keeps the community
// build compiling an empty package. Licensed under ee/LICENSE.
package forward
