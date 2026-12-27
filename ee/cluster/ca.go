//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/units"
)

// The cluster's CA, and how it is replaced. Every member holds a copy of its key,
// so a removed node may have one. The key is good for one thing: a joining node
// takes whoever has a certificate of the CA its token names for the writer, and
// sends it the token. Between members the state decides, which lists each one's
// certificate by its fingerprint.
//
// So a CA is replaced by one write on the writer, and no other certificate changes.
// The members' certificates of the CA before stay good because the state lists
// them; nothing else that key ever signs is taken. What makes the writer replace it
// is no marker but the state: it names the CA each removed node knew
// (RemovedNode.CA), and every member has it, so a writer that takes over with that
// CA replaces it as well.

// nodeCA is the CA as this process has it, with the certificate it shows to a
// joining node.
type nodeCA struct {
	*pki.CA
	join tls.Certificate
}

// setCA makes ca this process's. A joining node only takes a certificate of the CA
// its token names. When this node's own is of an earlier one, it is shown another
// for the same key, which is kept in memory only and is in no state.
func (n *Node) setCA(ca *pki.CA) error {
	c := &nodeCA{CA: ca, join: n.id.TLSCertificate(ca.Cert)}
	if ca.Key != nil && n.id.Cert.CheckSignatureFrom(ca.Cert) != nil {
		csr, err := pki.NewCSR(n.id.Key)
		if err != nil {
			return err
		}
		cert, err := ca.IssueNode(csr, n.id.NodeID, n.o.Now())
		if err != nil {
			return err
		}
		c.join = Identity{Cert: cert, Key: n.id.Key}.TLSCertificate(ca.Cert)
	}
	n.ca.Store(c)
	return nil
}

// shownCertificate is this node's certificate for a member, which asks for the node
// by its name in the cluster, and setCA's for everybody else.
func (n *Node) shownCertificate(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
	ca := n.ca.Load()
	if _, member := nodeIDFromHost(hello.ServerName); member {
		c := n.id.TLSCertificate(ca.Cert)
		return &c, nil
	}
	return &ca.join, nil
}

// checkCaller is what the listener asks of a certificate at the handshake: the state
// lists it, now or as a removed node's, or the cluster's CA issued it. It lets
// nobody in: the gate answers a caller that is no member, and so tells a removed
// node that it is one.
func (n *Node) checkCaller(cert *x509.Certificate) error {
	if st, err := n.store.Current(); err == nil {
		fp := pki.Fingerprint(cert)
		_, listed := st.ByFingerprint(fp)
		if listed || slices.ContainsFunc(st.Removed, func(r RemovedNode) bool { return r.Fingerprint == fp }) {
			return pki.VerifyListed(cert, n.o.Now())
		}
	}
	return pki.VerifyNode(cert, n.ca.Load().Cert, n.o.Now())
}

// knownCA reports whether a removed node had a copy of the key of the CA with this
// fingerprint.
func (s State) knownCA(fingerprint string) bool {
	return slices.ContainsFunc(s.Removed, func(r RemovedNode) bool { return r.CA == fingerprint })
}

// replacedCA reports whether the cluster has replaced its CA, or is about to.
func (s State) replacedCA() bool {
	return slices.ContainsFunc(s.Removed, func(r RemovedNode) bool { return r.CA != "" })
}

// needOldCA names the members that would refuse the others with another CA: their
// version of Sitebin checks who issued a member's certificate.
func (s State) needOldCA() []string {
	var out []string
	for _, e := range s.Nodes {
		if !e.NewCA {
			out = append(out, e.Name)
		}
	}
	return out
}

// needOldCAText says why the CA stays for these members, and what to do.
func needOldCAText(names []string) string {
	return "these nodes run an earlier version of Sitebin, which cannot go on with a new CA key: " + strings.Join(names, ", ") +
		"; update them, and the writer replaces the key by itself"
}

// takesCA says for a follower whether the writer's CA, which is not the one this node
// started with, is the cluster's all the same: it bears the cluster's name, the state
// says that the cluster replaces its CA, and no removed node knew this one.
func (n *Node) takesCA(cert *x509.Certificate) bool {
	st := n.cur.Load()
	return st != nil && cert.IsCA && cert.Subject.CommonName == pki.CAName(n.id.ClusterID) &&
		st.replacedCA() && !st.knownCA(pki.Fingerprint(cert))
}

// renewCA replaces the CA on the writer when a removed node knew it, unless a member
// needs it or a switchover runs, and finishes a replacement that was cut short. One
// write makes it (saveCA); the followers get it as the unit it is.
func (n *Node) renewCA() error {
	return withNodeLock(n.dir, func() error {
		st, err := n.store.readMember()
		if err != nil {
			return err
		}
		if running, err := n.store.handoverRunning(); err != nil || running || st.Writer != n.id.NodeID {
			return err
		}
		ca := n.ca.Load().CA
		if ca.Key == nil {
			return nil // a writer without the key admits nobody, and says so when a node joins
		}
		if st.knownCA(pki.Fingerprint(ca.Cert)) {
			if old := st.needOldCA(); len(old) > 0 {
				return fmt.Errorf("%s", needOldCAText(old))
			}
			if ca, err = pki.NewCA(st.ClusterID, n.o.Now()); err != nil {
				return err
			}
			// The secret of a token is good whatever CA the token names: one that
			// was caught with the old key must not work with the new one.
			if err := writeTokens(n.dir, tokenFile{}); err != nil {
				return err
			}
		} else if b, err := os.ReadFile(abs(n.dir, CACertFile)); err == nil && bytes.Equal(b, pki.EncodeCert(ca.Cert)) {
			return nil
		}
		if err := saveCA(n.dir, ca); err != nil {
			return err
		}
		if err := n.setCA(ca); err != nil {
			return err
		}
		n.journal.Mark(units.NameClusterCA, true)
		n.o.Logger.Warn("cluster: this cluster has a new CA key, because a node was removed; join tokens made before do not work any more")
		return nil
	})
}

// awaitNewCA waits until the running writer has replaced the CA that the removed
// node name knew, and says after wait why it has not. "" once it has.
func awaitNewCA(ctx context.Context, dataDir, name string, wait time.Duration) string {
	until := ". Until then, whoever has " + name + "'s folder can catch the token of a node that joins, if that node reaches them instead of the writer."
	for deadline := time.Now().Add(wait); ; time.Sleep(100 * time.Millisecond) {
		st, err := NewStateStore(dataDir).Current()
		if err == nil {
			var ca *pki.CA
			if ca, err = LoadCA(dataDir); err == nil && !st.knownCA(pki.Fingerprint(ca.Cert)) {
				return ""
			}
		}
		if err == nil {
			if old := st.needOldCA(); len(old) > 0 {
				return "The cluster's CA key was NOT replaced: " + needOldCAText(old) + until
			}
		}
		fresh, ferr := peersFresh(dataDir, time.Now())
		if stopped := ferr == nil && !fresh; stopped || ctx.Err() != nil || !time.Now().Before(deadline) {
			why := "Sitebin on this node does that next, by itself; its log says when"
			if stopped {
				why = "Sitebin does not run on this node, and does that by itself once it does"
			}
			if err != nil {
				why = err.Error()
			}
			return "The cluster's CA key was NOT replaced yet: " + why + until
		}
	}
}
