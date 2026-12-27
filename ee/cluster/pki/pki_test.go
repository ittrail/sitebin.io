//go:build ee

package pki

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"math/big"
	"regexp"
	"testing"
	"time"

	"github.com/ittrail/sitebin.io/internal/ids"
)

var t0 = time.Date(2026, 11, 9, 12, 0, 0, 0, time.UTC)

func newCA(t *testing.T) *CA {
	t.Helper()
	ca, err := NewCA(ids.New(), t0)
	if err != nil {
		t.Fatal(err)
	}
	return ca
}

func issue(t *testing.T, ca *CA, id string, now time.Time) (*x509.Certificate, *ecdsa.PrivateKey) {
	t.Helper()
	key, err := NewKey()
	if err != nil {
		t.Fatal(err)
	}
	csr, err := NewCSR(key)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := ca.IssueNode(csr, id, now)
	if err != nil {
		t.Fatal(err)
	}
	return cert, key
}

func TestNewCA(t *testing.T) {
	cid := ids.New()
	ca, err := NewCA(cid, t0)
	if err != nil {
		t.Fatal(err)
	}
	c := ca.Cert
	if !c.IsCA || !c.MaxPathLenZero || c.KeyUsage&x509.KeyUsageCertSign == 0 {
		t.Fatalf("not a constrained CA: %+v", c)
	}
	if !c.NotBefore.Equal(t0.Add(-time.Hour)) || !c.NotAfter.Equal(t0.Add(CAValidity)) {
		t.Fatalf("validity %v .. %v", c.NotBefore, c.NotAfter)
	}
	if c.Subject.CommonName != "Sitebin cluster "+cid {
		t.Fatalf("cn %q", c.Subject.CommonName)
	}
	if err := c.CheckSignatureFrom(c); err != nil {
		t.Fatal(err)
	}
	if ca.Key == nil {
		t.Fatal("no key")
	}
}

func TestIssueNode(t *testing.T) {
	ca := newCA(t)
	id := ids.New()
	key, _ := NewKey()
	csr, _ := NewCSR(key)
	cert, err := ca.IssueNode(csr, id, t0)
	if err != nil {
		t.Fatal(err)
	}
	for _, eku := range []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth} {
		_, err := cert.Verify(x509.VerifyOptions{
			Roots: ca.Pool(), DNSName: ServerName(id), CurrentTime: t0,
			KeyUsages: []x509.ExtKeyUsage{eku},
		})
		if err != nil {
			t.Fatalf("eku %v: %v", eku, err)
		}
	}
	if cert.Subject.CommonName != id {
		t.Fatalf("cn %q", cert.Subject.CommonName)
	}
	if !cert.NotAfter.Equal(t0.Add(NodeValidity)) {
		t.Fatalf("not after %v", cert.NotAfter)
	}
	if !cert.PublicKey.(*ecdsa.PublicKey).Equal(&key.PublicKey) {
		t.Fatal("public key differs from the CSR's")
	}
	if ServerName(id) != id+".node.sitebin.invalid" {
		t.Fatal(ServerName(id))
	}
}

func TestIssueNodeRefuses(t *testing.T) {
	ca := newCA(t)
	id := ids.New()
	key, _ := NewKey()
	csr, _ := NewCSR(key)

	bad := append([]byte(nil), csr...)
	bad[len(bad)-1] ^= 0xff
	if _, err := ca.IssueNode(bad, id, t0); !errors.Is(err, ErrBadCSR) {
		t.Fatalf("flipped signature: %v", err)
	}

	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	rcsr, err := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, rk)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ca.IssueNode(rcsr, id, t0); !errors.Is(err, ErrBadCSR) {
		t.Fatalf("rsa: %v", err)
	}

	k384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	c384, _ := x509.CreateCertificateRequest(rand.Reader, &x509.CertificateRequest{}, k384)
	if _, err := ca.IssueNode(c384, id, t0); !errors.Is(err, ErrBadCSR) {
		t.Fatalf("p384: %v", err)
	}

	if _, err := ca.IssueNode(csr, "not-an-id", t0); !errors.Is(err, ErrBadCSR) {
		t.Fatalf("id: %v", err)
	}
	if _, err := ca.IssueNode([]byte("garbage"), id, t0); !errors.Is(err, ErrBadCSR) {
		t.Fatalf("garbage: %v", err)
	}

	pub := &CA{Cert: ca.Cert}
	if _, err := pub.IssueNode(csr, id, t0); !errors.Is(err, ErrNoCAKey) {
		t.Fatalf("no key: %v", err)
	}
}

func TestVerifyNodeTolerantOfSkew(t *testing.T) {
	ca := newCA(t)
	cert, _ := issue(t, ca, ids.New(), t0)
	if err := VerifyNode(cert, ca.Cert, t0); err != nil {
		t.Fatal(err)
	}
	if err := VerifyNode(cert, ca.Cert, t0.Add(-5*time.Minute)); err != nil {
		t.Fatalf("5 min skew: %v", err)
	}
	if err := VerifyNode(cert, ca.Cert, t0.Add(-2*time.Hour)); err == nil {
		t.Fatal("2 h before issue verified")
	}
	other := newCA(t)
	if err := VerifyNode(cert, other.Cert, t0); err == nil {
		t.Fatal("verified against a foreign CA")
	}
}

func TestVerifyNodeRequiresBothUsages(t *testing.T) {
	ca := newCA(t)
	id := ids.New()
	mint := func(ekus ...x509.ExtKeyUsage) *x509.Certificate {
		t.Helper()
		key, _ := NewKey()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(7),
			Subject:      pkix.Name{CommonName: id},
			DNSNames:     []string{ServerName(id)},
			NotBefore:    t0.Add(-time.Hour),
			NotAfter:     t0.Add(NodeValidity),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ekus,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.Key)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if err := VerifyNode(mint(x509.ExtKeyUsageClientAuth), ca.Cert, t0); err == nil {
		t.Fatal("client-only certificate verified")
	}
	if err := VerifyNode(mint(x509.ExtKeyUsageServerAuth), ca.Cert, t0); err == nil {
		t.Fatal("server-only certificate verified")
	}
	if err := VerifyNode(mint(x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth), ca.Cert, t0); err != nil {
		t.Fatalf("both usages: %v", err)
	}
}

// x509 reads a certificate with no extended key usage as good
// for any, so the check must look at the certificate's own list.
func TestVerifyNodeRequiresBothEKUs(t *testing.T) {
	ca := newCA(t)
	id := ids.New()
	mint := func(ekus []x509.ExtKeyUsage) *x509.Certificate {
		t.Helper()
		key, _ := NewKey()
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(9),
			Subject:      pkix.Name{CommonName: id},
			DNSNames:     []string{ServerName(id)},
			NotBefore:    t0.Add(-time.Hour),
			NotAfter:     t0.Add(NodeValidity),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  ekus,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, ca.Cert, &key.PublicKey, ca.Key)
		if err != nil {
			t.Fatal(err)
		}
		c, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	if err := VerifyNode(mint(nil), ca.Cert, t0); err == nil {
		t.Fatal("a CA-signed certificate with no extended key usage verified")
	}
	if err := VerifyNode(mint([]x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}), ca.Cert, t0); err == nil {
		t.Fatal("a server-only certificate verified")
	}
	if err := VerifyNode(mint([]x509.ExtKeyUsage{x509.ExtKeyUsageAny}), ca.Cert, t0); err == nil {
		t.Fatal("a certificate good for any usage, but naming neither, verified")
	}
	if err := VerifyNode(mint([]x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth, x509.ExtKeyUsageServerAuth}), ca.Cert, t0); err != nil {
		t.Fatalf("both usages: %v", err)
	}
}

func TestVerifyNodeNilInputs(t *testing.T) {
	ca := newCA(t)
	cert, _ := issue(t, ca, ids.New(), t0)
	if err := VerifyNode(cert, nil, t0); err == nil {
		t.Fatal("nil CA verified")
	}
	if err := VerifyNode(nil, ca.Cert, t0); err == nil {
		t.Fatal("nil certificate verified")
	}
}

func TestFingerprint(t *testing.T) {
	ca := newCA(t)
	id := ids.New()
	key, _ := NewKey()
	csr, _ := NewCSR(key)
	a, _ := ca.IssueNode(csr, id, t0)
	b, _ := ca.IssueNode(csr, id, t0)
	fa := Fingerprint(a)
	if !regexp.MustCompile(`^sha256:[0-9a-f]{64}$`).MatchString(fa) {
		t.Fatal(fa)
	}
	if fa != Fingerprint(a) {
		t.Fatal("not stable")
	}
	if fa == Fingerprint(b) {
		t.Fatal("two certificates for one key share a fingerprint")
	}
}

func TestNodeIDOf(t *testing.T) {
	ca := newCA(t)
	id := ids.New()
	cert, _ := issue(t, ca, id, t0)
	if got, ok := NodeIDOf(cert); !ok || got != id {
		t.Fatalf("%q %v", got, ok)
	}
	if _, ok := NodeIDOf(ca.Cert); ok {
		t.Fatal("CA certificate has a node id")
	}
}

func TestPEMRoundTrip(t *testing.T) {
	ca := newCA(t)
	cert, key := issue(t, ca, ids.New(), t0)
	kp, err := EncodeKey(key)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := ParseKey(kp)
	if err != nil || !k2.Equal(key) {
		t.Fatalf("key: %v", err)
	}
	cp := EncodeCert(cert)
	c2, err := ParseCert(cp)
	if err != nil || !c2.Equal(cert) {
		t.Fatalf("cert: %v", err)
	}
	if _, err := ParseKey(cp); err == nil {
		t.Fatal("ParseKey accepted a certificate")
	}
	if _, err := ParseCert(kp); err == nil {
		t.Fatal("ParseCert accepted a key")
	}
	k384, _ := ecdsa.GenerateKey(elliptic.P384(), rand.Reader)
	der, _ := x509.MarshalPKCS8PrivateKey(k384)
	if _, err := ParseKey(pemBlock("PRIVATE KEY", der)); err == nil {
		t.Fatal("ParseKey accepted P-384")
	}
}

// A listed certificate is good whoever issued it, but not out of its dates, and a CA
// is no node.
func TestVerifyListed(t *testing.T) {
	ca := newCA(t)
	cert, _ := issue(t, ca, ids.New(), t0)
	if err := VerifyListed(cert, t0); err != nil {
		t.Errorf("a listed certificate is refused: %v", err)
	}
	if err := VerifyListed(cert, t0.Add(-2*time.Hour)); err == nil {
		t.Error("a certificate that is not valid yet passes")
	}
	if err := VerifyListed(cert, cert.NotAfter.Add(time.Hour)); err == nil {
		t.Error("an expired certificate passes")
	}
	if err := VerifyListed(ca.Cert, t0); err == nil {
		t.Error("a CA passes for a node")
	}
	if err := VerifyListed(nil, t0); err == nil {
		t.Error("no certificate passes")
	}
}
