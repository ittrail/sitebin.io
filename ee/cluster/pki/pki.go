//go:build ee

package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

const (
	CAValidity   = 20 * 365 * 24 * time.Hour
	NodeValidity = 10 * 365 * 24 * time.Hour
	// Backdate tolerates clock skew between nodes at issue time.
	Backdate = time.Hour
	// NodeDomain is never resolved: it only names a node inside its certificate.
	NodeDomain = "node.sitebin.invalid"
)

var (
	ErrBadCSR  = errors.New("pki: certificate request refused")
	ErrNoCAKey = errors.New("pki: this node holds the CA certificate but not its key")
)

// CA is a cluster's certificate authority. Key is nil on a node that holds only
// the certificate (every node but the writer).
type CA struct {
	Cert *x509.Certificate
	Key  *ecdsa.PrivateKey
}

// NewKey returns a fresh P-256 key.
func NewKey() (*ecdsa.PrivateKey, error) {
	return ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
}

func serial() (*big.Int, error) {
	return rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
}

// CAName is the common name of every CA of the cluster.
func CAName(clusterID string) string { return "Sitebin cluster " + clusterID }

// NewCA creates a self-signed CA for the cluster.
func NewCA(clusterID string, now time.Time) (*CA, error) {
	key, err := NewKey()
	if err != nil {
		return nil, err
	}
	sn, err := serial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          sn,
		Subject:               pkix.Name{CommonName: CAName(clusterID)},
		NotBefore:             now.Add(-Backdate),
		NotAfter:              now.Add(CAValidity),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
		MaxPathLen:            0,
		MaxPathLenZero:        true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, fmt.Errorf("pki: create CA certificate: %w", err)
	}
	cert, err := x509.ParseCertificate(der)
	if err != nil {
		return nil, fmt.Errorf("pki: parse CA certificate: %w", err)
	}
	return &CA{Cert: cert, Key: key}, nil
}

// IssueNode signs a node certificate for the public key in csrDER. The writer
// names the node: the CSR's own subject and names are ignored.
func (ca *CA) IssueNode(csrDER []byte, nodeID string, now time.Time) (*x509.Certificate, error) {
	if ca.Key == nil {
		return nil, ErrNoCAKey
	}
	if !ids.ValidID(nodeID) {
		return nil, ErrBadCSR
	}
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil || csr.CheckSignature() != nil {
		return nil, ErrBadCSR
	}
	pub, ok := csr.PublicKey.(*ecdsa.PublicKey)
	if !ok || pub.Curve != elliptic.P256() {
		return nil, ErrBadCSR
	}
	sn, err := serial()
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber:          sn,
		Subject:               pkix.Name{CommonName: nodeID},
		DNSNames:              []string{ServerName(nodeID)},
		NotBefore:             now.Add(-Backdate),
		NotAfter:              now.Add(NodeValidity),
		KeyUsage:              x509.KeyUsageDigitalSignature,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, pub, ca.Key)
	if err != nil {
		return nil, fmt.Errorf("pki: sign node certificate: %w", err)
	}
	return x509.ParseCertificate(der)
}

// Pool returns a pool holding only this CA.
func (ca *CA) Pool() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(ca.Cert)
	return p
}

// NewCSR builds a request for key. The subject is empty: the writer names the node.
func NewCSR(key *ecdsa.PrivateKey) ([]byte, error) {
	return x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, key)
}

// ServerName is the TLS server name a node's certificate carries.
func ServerName(nodeID string) string { return nodeID + "." + NodeDomain }

// NodeIDOf returns the node id a node certificate names, when its CN is a
// valid id and its DNS SAN is exactly ServerName(CN).
func NodeIDOf(cert *x509.Certificate) (string, bool) {
	cn := cert.Subject.CommonName
	if !ids.ValidID(cn) || len(cert.DNSNames) != 1 || cert.DNSNames[0] != ServerName(cn) {
		return "", false
	}
	return cn, true
}

// Fingerprint is "sha256:" and the lowercase hex SHA-256 of the certificate's DER.
func Fingerprint(cert *x509.Certificate) string {
	sum := sha256.Sum256(cert.Raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// VerifyNode checks that cert chains to caCert at now, is usable for both
// server and client authentication, and names a node by its DNS SAN.
func VerifyNode(cert, caCert *x509.Certificate, now time.Time) error {
	if cert == nil || caCert == nil {
		return errors.New("pki: certificate or CA missing")
	}
	id, ok := NodeIDOf(cert)
	if !ok {
		return errors.New("pki: not a node certificate")
	}
	// x509 takes a certificate that lists no extended key usage as good for
	// any, so the certificate's own list must name both.
	if !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageServerAuth) || !slices.Contains(cert.ExtKeyUsage, x509.ExtKeyUsageClientAuth) {
		return errors.New("pki: a node certificate must name both server and client authentication")
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	// VerifyOptions.KeyUsages means "any of", so verify once per usage: the
	// certificate must be good for both.
	for _, eku := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
		_, err := cert.Verify(x509.VerifyOptions{
			Roots:       roots,
			CurrentTime: now,
			DNSName:     ServerName(id),
			KeyUsages:   []x509.ExtKeyUsage{eku},
		})
		if err != nil {
			return fmt.Errorf("pki: node certificate does not verify: %w", err)
		}
	}
	return nil
}

// VerifyListed is VerifyNode for a certificate that the cluster state lists by its
// fingerprint, which stands for all of it, the signature included: whoever issued
// it, it is its own anchor. Its name, its uses and its dates are checked all the same.
func VerifyListed(cert *x509.Certificate, now time.Time) error { return VerifyNode(cert, cert, now) }

func pemBlock(typ string, der []byte) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: typ, Bytes: der})
}

// EncodeCert returns the certificate as PEM.
func EncodeCert(cert *x509.Certificate) []byte { return pemBlock("CERTIFICATE", cert.Raw) }

// ParseCert reads one PEM certificate.
func ParseCert(pemData []byte) (*x509.Certificate, error) {
	b, _ := pem.Decode(pemData)
	if b == nil || b.Type != "CERTIFICATE" {
		return nil, errors.New("pki: no certificate in PEM")
	}
	c, err := x509.ParseCertificate(b.Bytes)
	if err != nil {
		return nil, errors.New("pki: malformed certificate")
	}
	return c, nil
}

// EncodeKey returns the key as PKCS#8 PEM.
func EncodeKey(key *ecdsa.PrivateKey) ([]byte, error) {
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, errors.New("pki: cannot encode key")
	}
	return pemBlock("PRIVATE KEY", der), nil
}

// ParseKey reads a PKCS#8 PEM key and refuses anything but P-256. Errors never
// carry key material.
func ParseKey(pemData []byte) (*ecdsa.PrivateKey, error) {
	b, _ := pem.Decode(pemData)
	if b == nil || b.Type != "PRIVATE KEY" {
		return nil, errors.New("pki: no private key in PEM")
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, errors.New("pki: malformed private key")
	}
	ek, ok := k.(*ecdsa.PrivateKey)
	if !ok || ek.Curve != elliptic.P256() {
		return nil, errors.New("pki: private key is not ECDSA P-256")
	}
	return ek, nil
}
