//go:build ee

package cluster

import (
	"bytes"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

// Identity is this node's own identity: node.json plus its key and
// certificate.
type Identity struct {
	NodeID    string            `json:"node_id"`
	ClusterID string            `json:"cluster_id"`
	Name      string            `json:"name"`
	Cert      *x509.Certificate `json:"-"`
	Key       *ecdsa.PrivateKey `json:"-"`
}

func abs(dataDir, slash string) string { return filepath.Join(dataDir, filepath.FromSlash(slash)) }

// LoadIdentity reads the node's identity. ErrNoCluster when node.json is
// absent; an error when the key does not belong to the certificate.
func LoadIdentity(dataDir string) (Identity, error) {
	b, err := os.ReadFile(abs(dataDir, NodeFile))
	if errors.Is(err, os.ErrNotExist) {
		return Identity{}, ErrNoCluster
	}
	if err != nil {
		return Identity{}, err
	}
	var id Identity
	if err := json.Unmarshal(b, &id); err != nil {
		return Identity{}, fmt.Errorf("cluster: %s is not valid: %w", NodeFile, err)
	}
	certPEM, err := os.ReadFile(abs(dataDir, NodeCertFile))
	if err != nil {
		return Identity{}, err
	}
	keyPEM, err := os.ReadFile(abs(dataDir, NodeKeyFile))
	if err != nil {
		return Identity{}, err
	}
	if id.Cert, err = pki.ParseCert(certPEM); err != nil {
		return Identity{}, err
	}
	if id.Key, err = pki.ParseKey(keyPEM); err != nil {
		return Identity{}, err
	}
	pub, ok := id.Cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&id.Key.PublicKey) {
		return Identity{}, errors.New("cluster: the node key does not match the node certificate")
	}
	if cn, ok := pki.NodeIDOf(id.Cert); !ok || cn != id.NodeID {
		return Identity{}, errors.New("cluster: the node certificate does not name this node")
	}
	return id, nil
}

// TLSCertificate returns the node's certificate chain (leaf, CA) with its key.
func (id Identity) TLSCertificate(caCert *x509.Certificate) tls.Certificate {
	chain := [][]byte{id.Cert.Raw}
	if caCert != nil {
		chain = append(chain, caCert.Raw)
	}
	return tls.Certificate{Certificate: chain, PrivateKey: id.Key, Leaf: id.Cert}
}

// saveIdentity writes key, certificate and node.json (node.json last, so a
// crash in between leaves no identity).
func saveIdentity(dataDir string, id Identity) error {
	keyPEM, err := pki.EncodeKey(id.Key)
	if err != nil {
		return err
	}
	meta, err := json.MarshalIndent(id, "", "  ")
	if err != nil {
		return err
	}
	if err := writeDurable(abs(dataDir, NodeKeyFile), keyPEM); err != nil {
		return err
	}
	if err := writeDurable(abs(dataDir, NodeCertFile), pki.EncodeCert(id.Cert)); err != nil {
		return err
	}
	return writeDurable(abs(dataDir, NodeFile), append(meta, '\n'))
}

// errCAPair: ca.key holds the key of another CA than ca.crt names.
var errCAPair = errors.New("cluster: the CA key does not match the CA certificate")

// LoadCA reads the CA; Key is nil when ca.key is absent. ca.key also holds the
// certificate of its key (saveCA), which counts: ca.crt may still be that of the
// CA before. In the ca.key of an earlier version there is none.
func LoadCA(dataDir string) (*pki.CA, error) {
	certPEM, err := os.ReadFile(abs(dataDir, CACertFile))
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNoCluster
	}
	if err != nil {
		return nil, err
	}
	ca := &pki.CA{}
	if ca.Cert, err = pki.ParseCert(certPEM); err != nil {
		return nil, err
	}
	keyPEM, err := os.ReadFile(abs(dataDir, CAKeyFile))
	if errors.Is(err, os.ErrNotExist) {
		return ca, nil
	}
	if err != nil {
		return nil, err
	}
	if ca.Key, err = pki.ParseKey(keyPEM); err != nil {
		return nil, err
	}
	if _, rest := pem.Decode(keyPEM); len(bytes.TrimSpace(rest)) > 0 {
		if ca.Cert, err = pki.ParseCert(rest); err != nil {
			return nil, err
		}
	}
	pub, ok := ca.Cert.PublicKey.(*ecdsa.PublicKey)
	if !ok || !pub.Equal(&ca.Key.PublicKey) {
		return nil, errCAPair
	}
	return ca, nil
}

// saveCA writes the CA certificate, and its key only when ca.Key is set. The key's
// file comes first and holds the certificate too, so that the one write of it
// replaces a CA: whatever ends the process, key and certificate belong together.
func saveCA(dataDir string, ca *pki.CA) error {
	if ca.Key != nil {
		keyPEM, err := pki.EncodeKey(ca.Key)
		if err != nil {
			return err
		}
		if err := writeDurable(abs(dataDir, CAKeyFile), append(keyPEM, pki.EncodeCert(ca.Cert)...)); err != nil {
			return err
		}
	}
	return writeDurable(abs(dataDir, CACertFile), pki.EncodeCert(ca.Cert))
}
