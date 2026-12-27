//go:build ee

package containers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// apiVersion is the Engine API this client speaks. 1.45 (Docker 26) is the
// first with VolumeOptions.Subpath, which mounting one folder of a named data
// volume needs.
const apiVersion = "v1.45"

// Client is a small Docker Engine API client: the dozen calls the runtime
// makes, over the unix socket or TCP (a socket proxy). The official SDK would
// add a very large dependency tree to a binary whose selling point is having
// almost none.
type Client struct {
	hc   *http.Client
	base string
	dial dialer // for a connection the Engine hands over (Exec)
}

// errNotFound is the Engine's 404.
var errNotFound = errors.New("not found")

// NewClient connects to host: unix:///var/run/docker.sock or tcp://h:port.
func NewClient(host string) (*Client, error) {
	u, err := url.Parse(host)
	if err != nil {
		return nil, fmt.Errorf("docker host %q: %w", host, err)
	}
	tr := &http.Transport{MaxIdleConns: 4, IdleConnTimeout: 30 * time.Second}
	base := ""
	var d net.Dialer
	dial := d.DialContext
	switch u.Scheme {
	case "unix":
		sock := u.Path
		dial = func(ctx context.Context, _, _ string) (net.Conn, error) { return d.DialContext(ctx, "unix", sock) }
		base = "http://docker"
	case "tcp", "http":
		base = "http://" + u.Host
	default:
		return nil, fmt.Errorf("docker host %q: use unix:// or tcp://", host)
	}
	tr.DialContext = dial
	return &Client{hc: &http.Client{Transport: tr}, base: base + "/" + apiVersion, dial: dial}, nil
}

// engineError is a non-2xx answer with the Engine's own message.
type engineError struct {
	Status int
	Msg    string
}

func (e *engineError) Error() string { return fmt.Sprintf("docker: %d %s", e.Status, e.Msg) }

func (e *engineError) Is(target error) bool { return target == errNotFound && e.Status == 404 }

func (c *Client) do(ctx context.Context, method, path string, q url.Values, body any, out any) error {
	resp, err := c.raw(ctx, method, path, q, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if out != nil {
		return json.NewDecoder(resp.Body).Decode(out)
	}
	io.Copy(io.Discard, resp.Body)
	return nil
}

// raw sends a request and returns the response if it is a 2xx (or a 304,
// which the Engine uses for "already started / already stopped").
func (c *Client) raw(ctx context.Context, method, path string, q url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: %w", err)
	}
	if resp.StatusCode/100 == 2 || resp.StatusCode == 304 {
		return resp, nil
	}
	defer resp.Body.Close()
	var msg struct {
		Message string `json:"message"`
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if json.Unmarshal(b, &msg) != nil || msg.Message == "" {
		msg.Message = strings.TrimSpace(string(b))
	}
	return nil, &engineError{Status: resp.StatusCode, Msg: msg.Message}
}

// Ping reports whether the Engine answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.do(ctx, "GET", "/_ping", nil, nil, nil)
}

// ImageExists reports whether ref is present locally.
func (c *Client) ImageExists(ctx context.Context, ref string) (bool, error) {
	err := c.do(ctx, "GET", "/images/"+ref+"/json", nil, nil, nil)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	return err == nil, err
}

// Pull fetches repo@digest. The Engine streams progress and reports a
// failure INSIDE the stream with a 200, so the stream is read to the end.
func (c *Client) Pull(ctx context.Context, repo, digest string) error {
	resp, err := c.raw(ctx, "POST", "/images/create", url.Values{"fromImage": {repo}, "tag": {digest}}, nil)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&m); err == io.EOF {
			return nil
		} else if err != nil {
			return fmt.Errorf("docker: pull %s: %w", repo, err)
		}
		if m.Error != "" {
			return fmt.Errorf("docker: pull %s: %s", repo, m.Error)
		}
	}
}

// ContainerSummary is one entry of a container listing.
type ContainerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	State  string            `json:"State"`
	Labels map[string]string `json:"Labels"`
}

func labelFilter(labels ...string) url.Values {
	f, _ := json.Marshal(map[string][]string{"label": labels})
	return url.Values{"filters": {string(f)}}
}

// ContainerList lists containers (running or not) carrying every label.
func (c *Client) ContainerList(ctx context.Context, labels ...string) ([]ContainerSummary, error) {
	q := labelFilter(labels...)
	q.Set("all", "1")
	var out []ContainerSummary
	return out, c.do(ctx, "GET", "/containers/json", q, nil, &out)
}

// ContainerCreate creates a container and returns its id.
func (c *Client) ContainerCreate(ctx context.Context, name string, body CreateBody) (string, error) {
	var out struct {
		ID string `json:"Id"`
	}
	err := c.do(ctx, "POST", "/containers/create", url.Values{"name": {name}}, body, &out)
	return out.ID, err
}

// ContainerStart starts a container.
func (c *Client) ContainerStart(ctx context.Context, id string) error {
	return c.do(ctx, "POST", "/containers/"+id+"/start", nil, nil, nil)
}

// stopMargin is how much longer than its grace a stop may take. A container
// that outlives the grace is killed: the Engine waits 10 seconds for its end,
// kills it directly and waits 2, then 2 more. A signal that cannot be sent
// takes 2 seconds in place of the grace. That is 16 at most, and the rest is
// for a busy host.
const stopMargin = 20 * time.Second

// ContainerStop stops a container, which is killed when it still runs after
// grace. It returns once the container has ended; one that had ended before,
// or is gone, is not an error. After an error the container may still run, or
// end a little later.
func (c *Client) ContainerStop(ctx context.Context, id string, grace time.Duration) error {
	if id == "" {
		// The Engine's answer would be a 404, as for one that is gone.
		return errors.New("docker: stop: no container named")
	}
	// The Engine takes whole seconds, and a negative number as "never kill".
	grace = max((grace + time.Second - 1).Truncate(time.Second), 0)
	ctx, cancel := context.WithTimeout(ctx, grace+stopMargin)
	defer cancel()
	err := c.do(ctx, "POST", "/containers/"+id+"/stop", url.Values{"t": {strconv.Itoa(int(grace / time.Second))}}, nil, nil)
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

// ContainerWait waits until a container does not run and returns its exit
// code, or -1 and an error, also for one that is gone. Only ctx limits the
// wait. A container that was never started does not run either: its exit code
// is 0. One with a restart policy may run again by then: the code is that of
// the end before. An answer that broke off is an error too and says nothing
// about the container.
func (c *Client) ContainerWait(ctx context.Context, id string) (int, error) {
	// The Engine sends its 200 at once and this at the end. An Error without
	// a message is none.
	var out struct {
		StatusCode *int `json:"StatusCode"`
		Error      struct {
			Message string `json:"Message"`
		} `json:"Error"`
	}
	err := c.do(ctx, "POST", "/containers/"+id+"/wait", url.Values{"condition": {"not-running"}}, nil, &out)
	switch {
	case err != nil:
	case out.Error.Message != "":
		err = errors.New(out.Error.Message)
	case out.StatusCode == nil:
		err = errors.New("the answer has no exit code")
	default:
		return *out.StatusCode, nil
	}
	return -1, fmt.Errorf("docker: wait for container %s: %w", id, err)
}

// ContainerRemove stops (with a grace period) and removes a container, and
// any anonymous volume it had.
func (c *Client) ContainerRemove(ctx context.Context, id string) error {
	return c.remove(ctx, id, "1")
}

// ContainerRemoveKeepingVolumes is ContainerRemove that leaves the anonymous
// volumes there.
func (c *Client) ContainerRemoveKeepingVolumes(ctx context.Context, id string) error {
	return c.remove(ctx, id, "0")
}

func (c *Client) remove(ctx context.Context, id, volumes string) error {
	// A container that will not stop is removed by force below, so the
	// stop's own error changes nothing.
	_ = c.do(ctx, "POST", "/containers/"+id+"/stop", url.Values{"t": {"10"}}, nil, nil)
	err := c.do(ctx, "DELETE", "/containers/"+id, url.Values{"force": {"1"}, "v": {volumes}}, nil, nil)
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

// Resources are a container's limits as the Engine takes them, at creation
// (in HostConfig) and in an update.
type Resources struct {
	Memory     int64 `json:"Memory"`
	MemorySwap int64 `json:"MemorySwap"`
	NanoCpus   int64 `json:"NanoCpus"`
	PidsLimit  int64 `json:"PidsLimit"`
}

// ContainerUpdate changes a container's limits in place, running or not;
// the container is not restarted.
func (c *Client) ContainerUpdate(ctx context.Context, id string, r Resources) error {
	return c.do(ctx, "POST", "/containers/"+id+"/update", nil, r, nil)
}

// EngineInfo is the part of the Engine's /info the runtime reads: the
// host's size, which bounds what a container's limits can be.
type EngineInfo struct {
	NCPU     int   `json:"NCPU"`
	MemTotal int64 `json:"MemTotal"`
}

// Info describes the Engine's host.
func (c *Client) Info(ctx context.Context) (EngineInfo, error) {
	var out EngineInfo
	return out, c.do(ctx, "GET", "/info", nil, nil, &out)
}

// ContainerState is what a container does, and how it ended.
type ContainerState struct {
	Status    string    `json:"Status"` // created, running, exited, dead, ...
	Running   bool      `json:"Running"`
	ExitCode  int       `json:"ExitCode"`
	OOMKilled bool      `json:"OOMKilled"`
	StartedAt time.Time `json:"StartedAt"` // the last start; zero for one that never ran
}

// Inspect is the part of a container inspection the runtime reads.
type Inspect struct {
	ID    string         `json:"Id"`
	Name  string         `json:"Name"`
	Image string         `json:"Image"` // the image's id
	State ContainerState `json:"State"`
	// RestartCount is how often its restart policy started it again since it
	// was created.
	RestartCount int `json:"RestartCount"`
	// Config is what it was created with. Env has the image's own environment
	// too.
	Config struct {
		Image      string   `json:"Image"`
		Env        []string `json:"Env"`
		Entrypoint []string `json:"Entrypoint"`
		Cmd        []string `json:"Cmd"`
	} `json:"Config"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Source      string `json:"Source"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`
	// HostConfig.Mounts are the mounts as asked for: a volume's Subpath is
	// only here, Mounts names the whole volume.
	HostConfig struct {
		Mounts []Mount `json:"Mounts"`
		Memory int64   `json:"Memory"` // the limit it has now, in bytes
	} `json:"HostConfig"`
	NetworkSettings struct {
		// Networks are the container's attachments by network name; the MAC
		// address is how Sitebin finds its own interface on each.
		Networks map[string]Endpoint `json:"Networks"`
	} `json:"NetworkSettings"`
}

// Endpoint is one network attachment of a container.
type Endpoint struct {
	MacAddress string   `json:"MacAddress"`
	IPAddress  string   `json:"IPAddress"` // "" while the container does not run
	Aliases    []string `json:"Aliases"`   // the names it was attached under
}

// Stats is the part of a container's stats the usage sampler reads.
type Stats struct {
	Read   time.Time `json:"read"`
	Memory struct {
		Usage uint64            `json:"usage"`
		Stats map[string]uint64 `json:"stats"`
	} `json:"memory_stats"`
	CPU struct {
		Usage struct {
			Total uint64 `json:"total_usage"`
		} `json:"cpu_usage"`
	} `json:"cpu_stats"`
	Pids struct {
		Current uint64 `json:"current"`
	} `json:"pids_stats"`
	// Networks are the counters by interface name inside the container.
	Networks map[string]IfCounters `json:"networks"`
}

// IfCounters are one network interface's byte counters.
type IfCounters struct {
	Rx uint64 `json:"rx_bytes"`
	Tx uint64 `json:"tx_bytes"`
}

// ContainerStats reads a container's counters once, without the Engine's
// own second sample: the sampler computes rates from its previous one.
func (c *Client) ContainerStats(ctx context.Context, id string) (Stats, error) {
	var out Stats
	return out, c.do(ctx, "GET", "/containers/"+id+"/stats", url.Values{"stream": {"false"}, "one-shot": {"true"}}, nil, &out)
}

// ContainerInspect inspects a container by id or name.
func (c *Client) ContainerInspect(ctx context.Context, id string) (Inspect, error) {
	var out Inspect
	return out, c.do(ctx, "GET", "/containers/"+id+"/json", nil, nil, &out)
}

// ContainerLogs returns the last tail lines of stdout and stderr,
// demultiplexed. Containers run without a TTY, so the Engine frames each
// chunk with an 8-byte header.
func (c *Client) ContainerLogs(ctx context.Context, id string, tail int) (string, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "timestamps": {"1"}, "tail": {strconv.Itoa(tail)}}
	resp, err := c.raw(ctx, "GET", "/containers/"+id+"/logs", q, nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	return demux(io.LimitReader(resp.Body, 1<<20))
}

func demux(r io.Reader) (string, error) {
	br := bufio.NewReader(r)
	var out strings.Builder
	hdr := make([]byte, 8)
	for {
		if _, err := io.ReadFull(br, hdr); err != nil {
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return out.String(), nil
			}
			return out.String(), err
		}
		n := binary.BigEndian.Uint32(hdr[4:])
		if _, err := io.CopyN(&out, br, int64(n)); err != nil {
			return out.String(), nil
		}
	}
}

// NetworkSummary is one entry of a network listing.
type NetworkSummary struct {
	ID     string            `json:"Id"`
	Name   string            `json:"Name"`
	Labels map[string]string `json:"Labels"`
}

// NetworkList lists networks carrying every label.
func (c *Client) NetworkList(ctx context.Context, labels ...string) ([]NetworkSummary, error) {
	var out []NetworkSummary
	return out, c.do(ctx, "GET", "/networks", labelFilter(labels...), nil, &out)
}

// NetworkExists reports whether a network of that name exists.
func (c *Client) NetworkExists(ctx context.Context, name string) (bool, error) {
	err := c.do(ctx, "GET", "/networks/"+name, nil, nil, nil)
	if errors.Is(err, errNotFound) {
		return false, nil
	}
	return err == nil, err
}

// NetworkCreate creates a bridge network.
func (c *Client) NetworkCreate(ctx context.Context, name string, internal bool, labels, options map[string]string) error {
	body := map[string]any{"Name": name, "Driver": "bridge", "Internal": internal, "Labels": labels, "Options": options}
	return c.do(ctx, "POST", "/networks/create", nil, body, nil)
}

// NetworkRemove removes a network; one already gone is not an error.
func (c *Client) NetworkRemove(ctx context.Context, name string) error {
	err := c.do(ctx, "DELETE", "/networks/"+name, nil, nil, nil)
	if errors.Is(err, errNotFound) {
		return nil
	}
	return err
}

// NetworkConnect attaches a container. One already attached is not an error:
// this runs on every scan to re-attach Sitebin after a redeploy.
//
// ifname, when set, names the container's interface on the network (Engine
// 28+; an older Engine numbers it as ever): the container's stats are keyed
// by interface, and the name is how its counters are told apart.
func (c *Client) NetworkConnect(ctx context.Context, network, container string, ifname string) error {
	ep := map[string]any{}
	if ifname != "" {
		ep["DriverOpts"] = map[string]string{"com.docker.network.endpoint.ifname": ifname}
	}
	err := c.networkConnect(ctx, network, container, ep)
	if alreadyAttached(err) {
		return nil
	}
	return err
}

// NetworkConnectAs attaches a running container to the network of that name
// (not id) under names of its own: the network's other containers find it by
// them. Without an error it has an address there and every one of the names.
//
// The Engine sets names only when it attaches. A container that is attached
// without one of them is therefore detached and attached again, which ends its
// connections over this network and can change its address there: call this
// before it serves anything on the network. After an error it may be detached.
func (c *Client) NetworkConnectAs(ctx context.Context, network, container string, aliases ...string) error {
	as := EndpointConfig{Aliases: aliases}
	refused := c.networkConnect(ctx, network, container, as)
	if !alreadyAttached(refused) {
		return refused
	}
	// The same refusal comes when an endpoint of the container's name is left
	// over from before, or is another container's.
	in, err := c.ContainerInspect(ctx, container)
	if err != nil {
		return err
	}
	at := in.NetworkSettings.Networks[network]
	if at.IPAddress == "" {
		return fmt.Errorf("docker: container %s has no address on network %s: %w", container, network, refused)
	}
	if !slices.ContainsFunc(aliases, func(a string) bool { return !slices.Contains(at.Aliases, a) }) {
		return nil
	}
	if err := c.NetworkDisconnect(ctx, network, container); err != nil {
		return err
	}
	return c.networkConnect(ctx, network, container, as)
}

func (c *Client) networkConnect(ctx context.Context, network, container string, endpoint any) error {
	body := map[string]any{"Container": container, "EndpointConfig": endpoint}
	return c.do(ctx, "POST", "/networks/"+network+"/connect", nil, body, nil)
}

// alreadyAttached reports whether err is the Engine's refusal to attach a
// container a second time.
func alreadyAttached(err error) bool {
	var ee *engineError
	return errors.As(err, &ee) && (ee.Status == 403 || ee.Status == 409) && strings.Contains(ee.Msg, "already")
}

// NetworkDisconnect detaches a container; one not attached is not an error.
func (c *Client) NetworkDisconnect(ctx context.Context, network, container string) error {
	body := map[string]any{"Container": container, "Force": true}
	err := c.do(ctx, "POST", "/networks/"+network+"/disconnect", nil, body, nil)
	var ee *engineError
	if errors.Is(err, errNotFound) || (errors.As(err, &ee) && strings.Contains(ee.Msg, "not connected")) {
		return nil
	}
	return err
}

// ---- container create body: only the fields the runtime sets ----

// CreateBody is the Engine's container config.
type CreateBody struct {
	Image            string            `json:"Image"`
	Hostname         string            `json:"Hostname,omitempty"`
	User             string            `json:"User,omitempty"`
	Env              []string          `json:"Env,omitempty"`
	Entrypoint       []string          `json:"Entrypoint,omitempty"` // instead of the image's
	Cmd              []string          `json:"Cmd,omitempty"`
	WorkingDir       string            `json:"WorkingDir,omitempty"`
	Labels           map[string]string `json:"Labels,omitempty"`
	HostConfig       HostConfig        `json:"HostConfig"`
	NetworkingConfig *NetworkingConfig `json:"NetworkingConfig,omitempty"`
}

// HostConfig is the Engine's host config.
type HostConfig struct {
	Memory         int64             `json:"Memory,omitempty"`
	MemorySwap     int64             `json:"MemorySwap,omitempty"`
	NanoCpus       int64             `json:"NanoCpus,omitempty"`
	PidsLimit      int64             `json:"PidsLimit,omitempty"`
	CapDrop        []string          `json:"CapDrop,omitempty"`
	CapAdd         []string          `json:"CapAdd,omitempty"`
	SecurityOpt    []string          `json:"SecurityOpt,omitempty"`
	ReadonlyRootfs bool              `json:"ReadonlyRootfs,omitempty"`
	Tmpfs          map[string]string `json:"Tmpfs,omitempty"`
	Mounts         []Mount           `json:"Mounts,omitempty"`
	RestartPolicy  RestartPolicy     `json:"RestartPolicy"`
	LogConfig      LogConfig         `json:"LogConfig"`
	NetworkMode    string            `json:"NetworkMode,omitempty"`
	Runtime        string            `json:"Runtime,omitempty"`
	Init           bool              `json:"Init,omitempty"`
}

// Mount is one entry of HostConfig.Mounts.
type Mount struct {
	Type          string         `json:"Type"`
	Source        string         `json:"Source"`
	Target        string         `json:"Target"`
	ReadOnly      bool           `json:"ReadOnly,omitempty"`
	VolumeOptions *VolumeOptions `json:"VolumeOptions,omitempty"`
}

// VolumeOptions selects one directory of a named volume.
type VolumeOptions struct {
	NoCopy  bool   `json:"NoCopy,omitempty"`
	Subpath string `json:"Subpath,omitempty"`
}

// RestartPolicy is the Engine's restart policy.
type RestartPolicy struct {
	Name string `json:"Name"`
}

// LogConfig is the Engine's log driver config.
type LogConfig struct {
	Type   string            `json:"Type"`
	Config map[string]string `json:"Config,omitempty"`
}

// NetworkingConfig attaches the container at creation.
type NetworkingConfig struct {
	EndpointsConfig map[string]EndpointConfig `json:"EndpointsConfig"`
}

// EndpointConfig is one network attachment.
type EndpointConfig struct {
	Aliases []string `json:"Aliases,omitempty"`
}
