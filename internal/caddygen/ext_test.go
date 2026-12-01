package caddygen

import (
	"testing"

	"github.com/ittrail/sitebin.io/internal/ext"
)

// The header the Caddyfile removes before a request reaches an app is the
// one the writer's intake sets and its serving gate reads.
func TestPeerHeaderMirrorsExt(t *testing.T) {
	if peerHeader != ext.PeerTokenHeader {
		t.Fatalf("caddygen peerHeader %q != ext.PeerTokenHeader %q", peerHeader, ext.PeerTokenHeader)
	}
}
