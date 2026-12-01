//go:build ee

package cluster

import (
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/ittrail/sitebin.io/ee/cluster/repl"
)

var _ repl.Caller = writerCaller{}

// writerCaller is a follower's repl.Caller: every request goes to the
// writer the cluster state in memory (cur) names at the moment it is sent,
// over the node's mutual-TLS client.
type writerCaller struct{ n *Node }

var (
	errNoWriterState = errors.New("cluster: no cluster state names a writer")
	errOtherProtocol = errors.New("cluster: the writer answered in another cluster protocol")
)

// DoWriter sends req, whose URL carries a cluster path and query, to the
// writer. An answer in another protocol is closed and refused.
func (c writerCaller) DoWriter(req *http.Request) (*http.Response, error) {
	st := c.n.cur.Load()
	if st == nil || st.Writer == "" {
		return nil, errNoWriterState
	}
	u, err := url.Parse(NodeURL(st.Writer, req.URL.RequestURI()))
	if err != nil {
		return nil, err
	}
	req.URL, req.Host = u, u.Host
	resp, err := c.n.Client().Do(req)
	if err != nil {
		return nil, err
	}
	if err := requireProtocol(resp); err != nil {
		return nil, err
	}
	return resp, nil
}

// requireProtocol is what both callers to the writer, the replicator's and
// the forward's, require of an answer: this node's cluster protocol. Any
// other answer is closed and refused (errOtherProtocol).
func requireProtocol(resp *http.Response) error {
	if resp.Header.Get(ProtocolHeader) != strconv.Itoa(Protocol) {
		resp.Body.Close()
		return errOtherProtocol
	}
	return nil
}
