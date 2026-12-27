//go:build ee

package cluster

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/ids"
)

// JoinPath is the one route served without a member certificate: the joiner
// has none yet. Everything else sits behind the peer gate.
const JoinPath = "/cluster/v1/join"

const (
	maxJoinBody     = 64 << 10
	joinReadTimeout = 30 * time.Second
)

// codeSwitching answers a join or a leave while a switchover holds the
// writer's state frozen (409).
const codeSwitching = "SWITCHING"

// otherUser reports whether a joiner's id differs from this node's; an id
// either side does not know (Windows) is not compared.
func otherUser(theirs, ours *int) bool {
	return theirs != nil && ours != nil && *theirs != *ours
}

// userIDs prints a uid and a gid as uid:gid, "?" for one not known.
func userIDs(uid, gid *int) string {
	s := func(p *int) string {
		if p == nil {
			return "?"
		}
		return strconv.Itoa(*p)
	}
	return s(uid) + ":" + s(gid)
}

// printable reports whether s is at most max bytes with no control character.
func printable(s string, max int) bool {
	if len(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || r == utf8.RuneError {
			return false
		}
	}
	return true
}

type joinRequest struct {
	Protocol int    `json:"protocol"`
	Name     string `json:"name"`
	Address  string `json:"address"`
	Version  string `json:"version"`
	CSR      string `json:"csr"`
	UID      *int   `json:"uid,omitempty"`
	GID      *int   `json:"gid,omitempty"`
	NewCA    bool   `json:"new_ca,omitempty"` // NodeEntry.NewCA
}

type joinResponse struct {
	NodeID        string `json:"node_id"`
	ClusterID     string `json:"cluster_id"`
	Certificate   string `json:"certificate"`
	CACertificate string `json:"ca_certificate"`
	State         State  `json:"state"`
}

// handler is what Serve serves: the join route as is, everything else behind
// the peer gate. The split is here, not a path exemption inside the gate.
func (n *Node) handler() http.Handler {
	top := http.NewServeMux()
	top.Handle("POST "+JoinPath, http.HandlerFunc(n.handleJoin))
	top.Handle("/", n.gate(n.mux))
	return n.withProtocolHeader(top)
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return ""
}

// handleJoin admits a new node on the writer. The token is spent, the node
// listed (serving off) and its certificate issued under one node lock, so two
// joins with one token cannot both succeed and no concurrent state or token
// change is lost. Every refusal after the token's check keeps the token: a
// running switchover (409 SWITCHING), a name taken, and a joiner
// that runs as another uid or gid than this node (409 WRONG_USER).
func (n *Node) handleJoin(w http.ResponseWriter, r *http.Request) {
	// The route is open to anyone: a trickled body must not hold the
	// connection, so the deadline comes first. An error means the connection
	// cannot set one; harmless.
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(joinReadTimeout))
	st, err := n.store.Current()
	if err != nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "STATE_UNAVAILABLE", "the cluster state cannot be read")
		return
	}
	if st.Writer != n.id.NodeID {
		n.refuse(w, r, http.StatusConflict, "NOT_WRITER", "only the writer admits new nodes")
		return
	}
	// One CA for the whole request: a new one voids the tokens of the one before.
	ca := n.ca.Load()
	tok, err := ParseToken(bearer(r))
	if err != nil || tok.CAFingerprint != pki.Fingerprint(ca.Cert) {
		n.refuse(w, r, http.StatusUnauthorized, "TOKEN_INVALID", "the join token is unknown, used or expired")
		return
	}
	var req joinRequest
	body := http.MaxBytesReader(w, r.Body, maxJoinBody)
	if json.NewDecoder(body).Decode(&req) != nil || req.Protocol != Protocol ||
		ValidName(req.Name) != nil || !printable(req.Version, 64) {
		n.refuse(w, r, http.StatusBadRequest, "BAD_REQUEST", "the join request is not valid")
		return
	}
	if req.Address != "" && ValidAddress(req.Address) != nil {
		n.refuse(w, r, http.StatusBadRequest, "BAD_REQUEST", "the join request is not valid")
		return
	}
	block, _ := pem.Decode([]byte(req.CSR))
	if block == nil || block.Type != "CERTIFICATE REQUEST" {
		n.refuse(w, r, http.StatusBadRequest, "BAD_REQUEST", "the join request is not valid")
		return
	}
	csr, err := x509.ParseCertificateRequest(block.Bytes)
	if err != nil || csr.CheckSignature() != nil {
		n.refuse(w, r, http.StatusBadRequest, "BAD_REQUEST", "the join request is not valid")
		return
	}
	// Refuse a key IssueNode would refuse now, before the token is spent.
	if pub, ok := csr.PublicKey.(*ecdsa.PublicKey); !ok || pub.Curve != elliptic.P256() {
		n.refuse(w, r, http.StatusBadRequest, "BAD_REQUEST", "the join request key must be ECDSA P-256")
		return
	}
	if ca.Key == nil {
		n.refuse(w, r, http.StatusServiceUnavailable, "CA_KEY_MISSING", "this node holds no CA key")
		return
	}

	var (
		out   joinResponse
		fail  func()
		nowAt = n.o.Now()
	)
	refuse := func(status int, code, msg string) error {
		fail = func() { n.refuse(w, r, status, code, msg) }
		return errors.New(code)
	}
	refuseSwitching := func() error {
		return refuse(http.StatusConflict, codeSwitching, "a switchover is running on the writer; try the join again once it has ended")
	}
	err = withNodeLock(n.dir, func() error {
		ok, err := tokenValidLocked(n.dir, tok.Secret, nowAt)
		if err != nil {
			return err
		}
		if !ok {
			return refuse(http.StatusUnauthorized, "TOKEN_INVALID", "the join token is unknown, used or expired")
		}
		// The state is frozen while a switchover runs: refused
		// before the token is spent.
		switch running, err := n.store.handoverRunning(); {
		case err != nil:
			return err
		case running:
			return refuseSwitching()
		}
		cur, err := n.store.readMember()
		if err != nil {
			return err
		}
		if cur.Writer != n.id.NodeID {
			return refuse(http.StatusConflict, "NOT_WRITER", "only the writer admits new nodes")
		}
		// The members' certificates are not all of this CA any more, and an
		// earlier version takes no others. The token is kept.
		if !req.NewCA && cur.replacedCA() {
			return refuse(http.StatusConflict, "VERSION_TOO_OLD", "this cluster got a new CA key when a node was removed, and this node's version of Sitebin cannot join it; "+
				"install the version the writer runs ("+orUnknown(n.o.Version)+") on this node and join again with the same token")
		}
		if _, taken := cur.Find(req.Name); taken {
			// The token is kept: the joiner can retry under another name.
			return refuse(http.StatusConflict, "NAME_TAKEN", fmt.Sprintf(
				"a node named %s is already a member; if it is this node from an earlier attempt, remove it on the writer with: sitebin cluster remove %s",
				req.Name, req.Name))
		}
		// Every member reads the files the others wrote. The token is
		// kept: the joiner can retry once it runs as this node's user.
		if otherUser(req.UID, n.uid) || otherUser(req.GID, n.gid) {
			return refuse(http.StatusConflict, "WRONG_USER", fmt.Sprintf(
				"this node runs as uid:gid %s and the writer as %s; run every node of a cluster as the same user",
				userIDs(req.UID, req.GID), userIDs(n.uid, n.gid)))
		}
		// Issue before the token is spent: signing has no side effect and an
		// unlisted certificate grants nothing, so only the durable writes can
		// fail after the consume.
		nodeID := ids.New()
		cert, err := ca.IssueNode(block.Bytes, nodeID, nowAt)
		if err != nil {
			return err
		}
		entry := NodeEntry{
			ID: nodeID, Name: req.Name, Address: req.Address, Serving: false,
			Fingerprint: pki.Fingerprint(cert), JoinedAt: nowAt, Version: req.Version, NewCA: req.NewCA,
		}
		if err := consumeTokenLocked(n.dir, tok.Secret, nowAt); err != nil {
			return err
		}
		next, err := n.store.updateLocked(n.id.NodeID, func(s *State) error {
			s.Nodes = append(s.Nodes, entry)
			return nil
		})
		if errors.Is(err, ErrHandover) {
			// A switchover writes HandoverFile under the node lock, which
			// this join has held since the check above, so this is not
			// reached; were it, the token is spent and the joiner needs a
			// new one.
			return refuseSwitching()
		}
		if err != nil {
			return err
		}
		out = joinResponse{
			NodeID: nodeID, ClusterID: next.ClusterID, Certificate: string(pki.EncodeCert(cert)),
			CACertificate: string(pki.EncodeCert(ca.Cert)), State: next,
		}
		return nil
	})
	if fail != nil {
		fail()
		return
	}
	if err != nil {
		n.o.Logger.Error("cluster join failed", "remote", r.RemoteAddr, "error", err)
		writeError(w, http.StatusInternalServerError, "INTERNAL", "the join could not be completed")
		return
	}
	n.o.Logger.Info("node joined", "id", out.NodeID, "name", req.Name, "address", req.Address)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(out)
}
