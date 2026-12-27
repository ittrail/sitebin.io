//go:build ee

package cluster

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/dbreplica"
	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/internal/ids"
)

var (
	// ErrNotEmpty: a node joins only with an empty data folder.
	ErrNotEmpty = errors.New("cluster: a node joins only with an empty data folder")
	// ErrPinMismatch: the server is not signed by the CA the token names.
	ErrPinMismatch = errors.New("cluster: the server is not signed by the CA the token names; removing a node replaces the CA, so make a new token on the writer if one was removed since")
	// ErrBadJoinResponse: the writer's answer failed a check.
	ErrBadJoinResponse = errors.New("cluster: the writer's join answer does not check out; treat the join token as exposed: mint a new one on the writer and check its node list for a node you do not know")
)

// JoinTimeout bounds the whole join request.
const JoinTimeout = 30 * time.Second

const maxJoinResponse = 1 << 20

// Join makes the empty data folder a member of the cluster whose writer
// cfg.Join names. The token's CA fingerprint is pinned: the writer's
// certificate chain is verified against it BEFORE the request, and with it the
// token's secret, is written. A refusal is a *PeerError. Nothing is written
// unless the whole answer checks out, and cluster.json is written last, so a
// crash leaves a folder that can join again.
//
// Known limit: a member that answers at the address the joiner was given instead
// of the writer passes the pin, so the joiner sends it the token, and whoever has
// the token can join the real writer with it for the rest of its hour. A cluster
// trusts its members. A node that was removed does not pass: the cluster's CA is
// replaced then, and the tokens made before go with it (ca.go).
func Join(ctx context.Context, dataDir string, cfg Config, version string) (State, error) {
	if err := joinPreconditions(dataDir); err != nil {
		return State{}, err
	}
	for _, d := range []string{"sites", "accounts", "license"} {
		ents, err := os.ReadDir(abs(dataDir, d))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return State{}, err
		}
		for _, e := range ents {
			// Every enterprise start writes license/trial-start; like
			// cluster/id it says "started", not "holds data".
			if d == "license" && e.Name() == "trial-start" {
				continue
			}
			return State{}, fmt.Errorf("%w: %s/ is not empty", ErrNotEmpty, d)
		}
	}
	// Leftovers of an interrupted init: this folder was a writer's.
	for _, f := range []string{CAKeyFile, TokensFile} {
		if _, err := os.Stat(abs(dataDir, f)); err == nil {
			return State{}, fmt.Errorf("%w: %s exists", ErrNotEmpty, f)
		} else if !errors.Is(err, os.ErrNotExist) {
			return State{}, err
		}
	}
	tok, err := ParseToken(cfg.JoinToken)
	if err != nil {
		return State{}, err
	}
	if err := ValidAddress(cfg.Join); err != nil {
		return State{}, err
	}
	if err := ValidName(cfg.Name); err != nil {
		return State{}, err
	}
	if cfg.Address != "" {
		if err := ValidAddress(cfg.Address); err != nil {
			return State{}, err
		}
	}
	key, err := pki.NewKey()
	if err != nil {
		return State{}, err
	}
	csrDER, err := pki.NewCSR(key)
	if err != nil {
		return State{}, err
	}
	uid, gid := processIDs()
	reqBody, err := json.Marshal(joinRequest{
		Protocol: Protocol, Name: cfg.Name, Address: cfg.Address, Version: version,
		CSR: string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE REQUEST", Bytes: csrDER})),
		UID: uid, GID: gid, NewCA: true,
	})
	if err != nil {
		return State{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, JoinTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+cfg.Join+JoinPath, bytes.NewReader(reqBody))
	if err != nil {
		return State{}, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.JoinToken)
	req.Header.Set("Content-Type", "application/json")
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				MinVersion: tls.VersionTLS13,
				// No certificate is presented: the joiner has none yet.
				// InsecureSkipVerify only switches off the default name
				// verification; VerifyConnection does the real one against
				// the pinned CA, before any request byte is written.
				InsecureSkipVerify: true,
				VerifyConnection: func(cs tls.ConnectionState) error {
					return verifyPinned(cs.PeerCertificates, tok.CAFingerprint, time.Now())
				},
			},
			TLSHandshakeTimeout: 10 * time.Second,
			DisableKeepAlives:   true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	resp, err := client.Do(req)
	if err != nil {
		return State{}, err
	}
	if resp.StatusCode != http.StatusOK {
		return State{}, decodePeerError(resp)
	}
	defer resp.Body.Close()
	var ans joinResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxJoinResponse)).Decode(&ans); err != nil {
		return State{}, ErrBadJoinResponse
	}
	id, ca, err := checkJoinAnswer(ans, tok.CAFingerprint, key, cfg.Name)
	if err != nil {
		return State{}, err
	}

	err = withNodeLock(dataDir, func() error {
		if err := joinPreconditions(dataDir); err != nil {
			return err
		}
		if old, err := ReadID(dataDir); err == nil && old != ans.ClusterID {
			slog.Warn("cluster: replacing this instance's cluster id with the cluster's", "old", old, "new", ans.ClusterID)
		}
		// The files come from the writer now. What this folder lacked when it
		// left an earlier cluster must not count once it is the writer.
		if err := dbreplica.ForgetNotHere(dataDir); err != nil {
			return err
		}
		if err := writeDurable(abs(dataDir, IDFile), []byte(ans.ClusterID+"\n")); err != nil {
			return err
		}
		if err := saveCA(dataDir, ca); err != nil {
			return err
		}
		if err := saveIdentity(dataDir, id); err != nil {
			return err
		}
		b, err := encodeState(ans.State)
		if err != nil {
			return err
		}
		return writeDurable(abs(dataDir, StateFile), b)
	})
	if err != nil {
		return State{}, err
	}
	return ans.State, nil
}

// processIDs are the uid and gid this process runs as, which a join and a
// poll report; nil where the platform has none (-1 on Windows).
func processIDs() (uid, gid *int) {
	if u := os.Getuid(); u >= 0 {
		uid = &u
	}
	if g := os.Getgid(); g >= 0 {
		gid = &g
	}
	return uid, gid
}

// joinPreconditions checks the left marker, then cluster.json.
func joinPreconditions(dataDir string) error {
	for _, c := range []struct {
		file string
		err  error
	}{{LeftFile, ErrLeft}, {StateFile, ErrClusterOn}} {
		if _, err := os.Stat(abs(dataDir, c.file)); err == nil {
			return c.err
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

// verifyPinned requires a CA with the pinned fingerprint in the chain, and the
// leaf to verify against it for server authentication.
func verifyPinned(chain []*x509.Certificate, pin string, now time.Time) error {
	var ca *x509.Certificate
	for _, c := range chain {
		if pki.Fingerprint(c) == pin && c.IsCA {
			ca = c
		}
	}
	if ca == nil || len(chain) == 0 || bytes.Equal(chain[0].Raw, ca.Raw) {
		return ErrPinMismatch
	}
	roots := x509.NewCertPool()
	roots.AddCert(ca)
	_, err := chain[0].Verify(x509.VerifyOptions{
		Roots: roots, CurrentTime: now, KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	if err != nil {
		return ErrPinMismatch
	}
	return nil
}

// checkJoinAnswer verifies everything the writer sent and builds what is to
// be saved. Nothing is written here.
func checkJoinAnswer(ans joinResponse, pin string, key *ecdsa.PrivateKey, name string) (Identity, *pki.CA, error) {
	bad := func() (Identity, *pki.CA, error) { return Identity{}, nil, ErrBadJoinResponse }
	caCert, err := pki.ParseCert([]byte(ans.CACertificate))
	if err != nil || pki.Fingerprint(caCert) != pin || !caCert.IsCA {
		return bad()
	}
	cert, err := pki.ParseCert([]byte(ans.Certificate))
	if err != nil {
		return bad()
	}
	if pki.VerifyNode(cert, caCert, time.Now()) != nil {
		return bad()
	}
	if pub, ok := cert.PublicKey.(*ecdsa.PublicKey); !ok || !pub.Equal(&key.PublicKey) {
		return bad()
	}
	if nid, ok := pki.NodeIDOf(cert); !ok || nid != ans.NodeID || !ids.ValidID(ans.NodeID) {
		return bad()
	}
	st := ans.State
	if st.Validate() != nil || !ids.ValidID(ans.ClusterID) || st.ClusterID != ans.ClusterID {
		return bad()
	}
	if e, ok := st.Node(ans.NodeID); !ok || e.Fingerprint != pki.Fingerprint(cert) || e.Serving || e.Name != name {
		return bad()
	}
	return Identity{NodeID: ans.NodeID, ClusterID: ans.ClusterID, Name: name, Cert: cert, Key: key},
		&pki.CA{Cert: caCert}, nil
}
