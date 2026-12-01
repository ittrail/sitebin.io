//go:build ee

package cluster

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

// refusalDrain is how long net/http may keep reading the body of a refused
// request before it closes the connection.
const refusalDrain = time.Second

type peerKey struct{}

// PeerFrom returns the member whose certificate opened the request.
func PeerFrom(ctx context.Context) (NodeEntry, bool) {
	e, ok := ctx.Value(peerKey{}).(NodeEntry)
	return e, ok
}

// writeError answers {"error":"CODE","message":"..."}.
func writeError(w http.ResponseWriter, status int, code, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code, "message": msg})
}

func (n *Node) withProtocolHeader(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ProtocolHeader, strconv.Itoa(Protocol))
		next.ServeHTTP(w, r)
	})
}

// refuse answers a refusal; the log names the remote address and the code only.
func (n *Node) refuse(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	n.o.Logger.Warn("cluster peer refused", "remote", r.RemoteAddr, "code", code)
	// The request body may be unread. net/http still drains up to 256 KiB of
	// it before it closes the connection, whatever Connection says, so the
	// drain gets a short deadline: a slow client cannot stretch it out.
	// An error means the connection cannot set one; harmless.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(refusalDrain))
	w.Header().Set("Connection", "close")
	writeError(w, status, code, msg)
}

// gate admits a request only when its certificate is the one the state lists.
// The state is read again on every request, not only at the handshake: a node
// removed from the cluster is refused on its next request even over a
// connection that is already open.
func (n *Node) gate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || len(r.TLS.PeerCertificates) == 0 {
			n.refuse(w, r, http.StatusUnauthorized, "CERTIFICATE_REQUIRED", "a cluster member certificate is required")
			return
		}
		st, err := n.store.Current()
		if err != nil {
			n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
			return
		}
		leaf := r.TLS.PeerCertificates[0]
		entry, ok := st.ByFingerprint(pki.Fingerprint(leaf))
		if id, named := pki.NodeIDOf(leaf); !ok || !named || id != entry.ID {
			n.refuse(w, r, http.StatusForbidden, "NOT_A_MEMBER", "this certificate is not listed in the cluster state")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), peerKey{}, entry)))
	})
}
