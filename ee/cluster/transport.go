//go:build ee

package cluster

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/ee/cluster/pki"
	"github.com/ittrail/sitebin.io/ee/cluster/wire"
)

// PeerError is a refusal another node answered.
type PeerError = wire.PeerError

// decodePeerError turns an error response into a *PeerError and closes its
// body. A body that is not the cluster's error shape still yields an error
// carrying the status.
func decodePeerError(resp *http.Response) error { return wire.DecodePeerError(resp) }

// NodeURL is the URL of path on the node with the given id; the Client dials
// the address the cluster state lists for it.
func NodeURL(nodeID, path string) string { return "https://" + pki.ServerName(nodeID) + path }

// Client calls other members over mutual TLS. It has no overall timeout:
// callers set deadlines on the request context.
type Client struct {
	n      *Node
	http   *http.Client
	dialer *net.Dialer // every connection's, to the address the state lists
}

func nodeIDFromHost(host string) (string, bool) {
	id, ok := strings.CutSuffix(host, "."+pki.NodeDomain)
	return id, ok && id != ""
}

// dialTimeout bounds a dial and a TLS handshake to another member, and the
// intake's dial to this node's own Caddy.
const dialTimeout = 5 * time.Second

// tcpUserTimeout is how long a connection to another member keeps data the
// member has not acknowledged before it gives up (TCP_USER_TIMEOUT, Linux
// only; dialControl): a call to a member whose host vanished fails within
// it, not after the kernel's retransmissions, which take about 15 minutes.
// It also cuts a connection whose data stays unsent that long because the
// member stopped reading (a zero window): a live member that leaves a
// forwarded body unread for 30 s loses that forward. Every stall the
// cluster itself makes stays well below that (holdMax, drainMax); a longer
// one must raise this first.
const tcpUserTimeout = 30 * time.Second

// clientOptions tune a Client's transport and dialer. The zero value is the
// node's own client for the cluster protocol.
type clientOptions struct {
	// maxIdlePerHost is how many idle connections to one member are kept;
	// 0 is net/http's default.
	maxIdlePerHost int
	// disableCompression sends a request's own Accept-Encoding, or none,
	// and relays the answer as it came: the transport never asks for gzip
	// itself and never decodes it.
	disableCompression bool
	// idleTimeout closes a connection idle that long; 0 keeps it until the
	// peer closes it.
	idleTimeout time.Duration
	// keepAlive is the TCP keep-alive of every connection; the zero value is
	// Go's default.
	keepAlive net.KeepAliveConfig
}

func (n *Node) newClient(co clientOptions) *Client {
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAliveConfig: co.keepAlive, Control: dialControl}
	tr := &http.Transport{
		MaxIdleConnsPerHost: co.maxIdlePerHost,
		DisableCompression:  co.disableCompression,
		IdleConnTimeout:     co.idleTimeout,
		TLSClientConfig:     n.peerTLS(),
		TLSHandshakeTimeout: dialTimeout,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, err := net.SplitHostPort(addr)
			if err != nil {
				host = addr
			}
			id, ok := nodeIDFromHost(host)
			if !ok {
				return nil, ErrNoAddress
			}
			address, err := n.nodeAddress(id)
			if err != nil {
				return nil, err
			}
			return dialer.DialContext(ctx, network, address)
		},
	}
	return &Client{n: n, dialer: dialer, http: &http.Client{
		Transport:     tr,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// nodeAddress is the address the state lists for the node with that id.
func (n *Node) nodeAddress(id string) (string, error) {
	st, err := n.store.Current()
	if err != nil {
		return "", err
	}
	e, ok := st.Node(id)
	if !ok || e.Address == "" {
		return "", ErrNoAddress
	}
	return e.Address, nil
}

// peerTLS is how this node opens a connection to another member: with its
// own certificate, and only to the one the state lists for the node that the
// server name names.
func (n *Node) peerTLS() *tls.Config {
	return &tls.Config{
		MinVersion:   tls.VersionTLS13,
		Certificates: []tls.Certificate{n.id.TLSCertificate(n.ca.Load().Cert)},
		// Only the search for an issuer is skipped: the state lists the one
		// certificate the member may show, and checkListed requires it.
		InsecureSkipVerify: true,
		Time:               n.o.Now,
		VerifyConnection: func(cs tls.ConnectionState) error {
			return n.checkListed(cs.ServerName, cs.PeerCertificates)
		},
	}
}

// CloseIdleConnections closes the connections the client keeps idle: Boot
// calls it on a node it drops for another Open of the same folder.
func (c *Client) CloseIdleConnections() { c.http.CloseIdleConnections() }

// checkListed requires the leaf to be the certificate the state lists for the
// node that serverName names, and to be good for it now.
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
	if name, _ := pki.NodeIDOf(certs[0]); name != id {
		return ErrNotListed
	}
	return pki.VerifyListed(certs[0], n.o.Now())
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
