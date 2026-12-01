//go:build ee

package cluster

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
)

// PeerError is a refusal another node answered.
type PeerError struct {
	Status        int
	Code, Message string
}

func (e *PeerError) Error() string { return e.Code + ": " + e.Message }

// decodePeerError turns an error response into a *PeerError and closes its
// body. A body that is not the cluster's error shape still yields an error
// carrying the status.
func decodePeerError(resp *http.Response) error {
	defer resp.Body.Close()
	var body struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<10))
	if json.Unmarshal(b, &body) != nil || body.Error == "" {
		body.Error = fmt.Sprintf("HTTP_%d", resp.StatusCode)
		body.Message = http.StatusText(resp.StatusCode)
	}
	return &PeerError{Status: resp.StatusCode, Code: body.Error, Message: body.Message}
}

// NodeURL is the URL of path on the node with the given id; the Client dials
// the address the cluster state lists for it.
func NodeURL(nodeID, path string) string { return "https://" + pki.ServerName(nodeID) + path }

// Client calls other members over mutual TLS. It has no overall timeout:
// callers set deadlines on the request context.
type Client struct {
	n    *Node
	http *http.Client
}

func nodeIDFromHost(host string) (string, bool) {
	id, ok := strings.CutSuffix(host, "."+pki.NodeDomain)
	return id, ok && id != ""
}

func (n *Node) newClient() *Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{n.id.TLSCertificate(n.ca.Cert)},
			RootCAs:      n.ca.Pool(),
			Time:         n.o.Now,
			VerifyConnection: func(cs tls.ConnectionState) error {
				return n.checkListed(cs.ServerName, cs.PeerCertificates)
			},
		},
		TLSHandshakeTimeout: 5 * time.Second,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			id, ok := nodeIDFromHost(host)
			if !ok {
				return nil, ErrNoAddress
			}
			st, err := n.store.Current()
			if err != nil {
				return nil, err
			}
			e, ok := st.Node(id)
			if !ok || e.Address == "" {
				return nil, ErrNoAddress
			}
			return dialer.DialContext(ctx, network, e.Address)
		},
	}
	return &Client{n: n, http: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// checkListed requires the leaf to be the certificate the state lists for the
// node that serverName names.
func (n *Node) checkListed(serverName string, certs []*x509.Certificate) error {
	id, ok := nodeIDFromHost(serverName)
	if !ok || len(certs) == 0 {
		return ErrNotListed
	}
	st, err := n.store.Current()
	if err != nil {
		return err
	}
	e, ok := st.Node(id)
	if !ok || e.Fingerprint != pki.Fingerprint(certs[0]) {
		return ErrNotListed
	}
	return nil
}

// errNotHTTPS refuses a request that would not use TLS.
var errNotHTTPS = errors.New("cluster: peers are reached over https only")

// Do sends req to the node its URL names. Only https is spoken and a redirect
// is never followed (the 3xx is returned as is). The answering certificate is
// checked against the state at the handshake and again on every response,
// against the node the caller asked for, so a connection kept open past a
// node's replacement is not trusted.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	if req.URL == nil || req.URL.Scheme != "https" {
		return nil, errNotHTTPS
	}
	want := req.URL.Hostname()
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.TLS == nil {
		resp.Body.Close()
		return nil, ErrNotListed
	}
	if err := c.n.checkListed(want, resp.TLS.PeerCertificates); err != nil {
		resp.Body.Close()
		return nil, err
	}
	return resp, nil
}
