//go:build ee

package containers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// engineOf is a client of an Engine that answers with h.
func engineOf(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := NewClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// pipeEngineOf is engineOf inside a synctest bubble, where time passes at
// once. A connection or a goroutine a call leaves behind fails the test: the
// client's idle connections are closed when it ends, and nothing else is.
func pipeEngineOf(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	c, err := NewClient("unix:///not-used.sock")
	if err != nil {
		t.Fatal(err)
	}
	ln := &pipeListener{conns: make(chan net.Conn), closed: make(chan struct{})}
	tr := c.hc.Transport.(*http.Transport)
	tr.DialContext = ln.dial
	srv := &http.Server{Handler: h}
	go srv.Serve(ln)
	t.Cleanup(func() {
		tr.CloseIdleConnections()
		ln.Close()
	})
	return c
}

// lasts is a request the Engine answers after d, unless the client hangs up.
func lasts(r *http.Request, d time.Duration) {
	select {
	case <-time.After(d):
	case <-r.Context().Done():
	}
}

type pipeListener struct {
	conns  chan net.Conn
	closed chan struct{}
	once   sync.Once
}

func (l *pipeListener) dial(ctx context.Context, _, _ string) (net.Conn, error) {
	client, engine := net.Pipe()
	select {
	case l.conns <- engine:
		return client, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (l *pipeListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *pipeListener) Close() error   { l.once.Do(func() { close(l.closed) }); return nil }
func (l *pipeListener) Addr() net.Addr { return &net.UnixAddr{Name: "pipe", Net: "unix"} }

func TestContainerUpdateAndInfo(t *testing.T) {
	var method, path string
	var body map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.45/info":
			io.WriteString(w, `{"NCPU":6,"MemTotal":16762245120,"Name":"host"}`)
		case "/v1.45/containers/gone/update":
			w.WriteHeader(404)
			io.WriteString(w, `{"message":"No such container: gone"}`)
		default:
			method, path = r.Method, r.URL.Path
			body = map[string]any{}
			json.NewDecoder(r.Body).Decode(&body)
			io.WriteString(w, `{"Warnings":[]}`)
		}
	}))
	defer srv.Close()
	c, err := NewClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	if err := c.ContainerUpdate(ctx, "sb-x-app", Resources{Memory: 1 << 30, MemorySwap: 1 << 30, NanoCpus: 1e9, PidsLimit: 512}); err != nil {
		t.Fatal(err)
	}
	if method != "POST" || path != "/v1.45/containers/sb-x-app/update" {
		t.Errorf("request = %s %s", method, path)
	}
	want := map[string]any{"Memory": float64(1 << 30), "MemorySwap": float64(1 << 30), "NanoCpus": float64(1e9), "PidsLimit": float64(512)}
	if len(body) != len(want) {
		t.Errorf("body = %v", body)
	}
	for k, v := range want {
		if body[k] != v {
			t.Errorf("body[%s] = %v, want %v", k, body[k], v)
		}
	}
	if err := c.ContainerUpdate(ctx, "gone", Resources{Memory: 1}); !errors.Is(err, errNotFound) {
		t.Errorf("a missing container: %v", err)
	}

	info, err := c.Info(ctx)
	if err != nil || info.NCPU != 6 || info.MemTotal != 16762245120 {
		t.Errorf("info = %+v, %v", info, err)
	}
}

func TestContainerStats(t *testing.T) {
	var path, query string
	var connect map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/connect"):
			connect = map[string]any{}
			json.NewDecoder(r.Body).Decode(&connect)
		default:
			path, query = r.URL.Path, r.URL.RawQuery
			io.WriteString(w, `{"read":"2026-10-25T09:00:10.5Z","networks":{"eth0":{"rx_bytes":100,"tx_bytes":200},"egress0":{"rx_bytes":3000,"tx_bytes":4000}},
				"memory_stats":{"usage":130000000,"limit":2147483648,"stats":{"inactive_file":1000000}},
				"cpu_stats":{"cpu_usage":{"total_usage":68395000}},"pids_stats":{"current":12,"limit":512}}`)
		}
	}))
	defer srv.Close()
	c, _ := NewClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	st, err := c.ContainerStats(context.Background(), "sb-x-app")
	if err != nil {
		t.Fatal(err)
	}
	if path != "/v1.45/containers/sb-x-app/stats" || query != "one-shot=true&stream=false" {
		t.Errorf("request = %s ? %s", path, query)
	}
	if st.Memory.Usage != 130000000 || st.Memory.Stats["inactive_file"] != 1000000 || st.CPU.Usage.Total != 68395000 ||
		st.Pids.Current != 12 || st.Networks["egress0"].Rx != 3000 || st.Networks["eth0"].Tx != 200 || st.Read.Second() != 10 {
		t.Errorf("stats = %+v", st)
	}

	if err := c.NetworkConnect(context.Background(), "sb-x-egress", "cid", "egress0"); err != nil {
		t.Fatal(err)
	}
	ec, _ := connect["EndpointConfig"].(map[string]any)
	opts, _ := ec["DriverOpts"].(map[string]any)
	if connect["Container"] != "cid" || opts["com.docker.network.endpoint.ifname"] != "egress0" {
		t.Errorf("connect body = %v", connect)
	}
	c.NetworkConnect(context.Background(), "sb-x", "self", "")
	if ec, _ := connect["EndpointConfig"].(map[string]any); ec["DriverOpts"] != nil {
		t.Errorf("an unnamed connect sent driver options: %v", connect)
	}
}

func TestContainerStop(t *testing.T) {
	var asked []string
	answer := 204
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.Method+" "+r.URL.String())
		w.WriteHeader(answer)
	}))
	defer srv.Close()
	c, err := NewClient("tcp://" + srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	if err := c.ContainerStop(context.Background(), "c1", time.Minute); err != nil {
		t.Fatal(err)
	}
	answer = 304 // stopped already
	if err := c.ContainerStop(context.Background(), "c1", 10*time.Second); err != nil {
		t.Errorf("a stopped container: %v", err)
	}
	want := []string{"POST /" + apiVersion + "/containers/c1/stop?t=60", "POST /" + apiVersion + "/containers/c1/stop?t=10"}
	if !slices.Equal(asked, want) {
		t.Errorf("asked %v, want %v", asked, want)
	}
}

func TestNetworkConnectAsSendsAliases(t *testing.T) {
	var request, body string
	status, answer := 200, ""
	c := engineOf(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		request, body = r.Method+" "+r.URL.Path, string(b)
		w.WriteHeader(status)
		io.WriteString(w, answer)
	})
	ctx := context.Background()
	if err := c.NetworkConnectAs(ctx, "sb-x-replica", "self", "db-source", "db-other"); err != nil {
		t.Fatal(err)
	}
	if want := "POST /v1.45/networks/sb-x-replica/connect"; request != want {
		t.Errorf("request = %s, want %s", request, want)
	}
	if want := `{"Container":"self","EndpointConfig":{"Aliases":["db-source","db-other"]}}`; body != want {
		t.Errorf("body = %s, want %s", body, want)
	}

	status, answer = 404, `{"message":"network sb-x-replica not found"}`
	if err := c.NetworkConnectAs(ctx, "sb-x-replica", "self", "db-source"); !errors.Is(err, errNotFound) {
		t.Errorf("a missing network: %v", err)
	}
}

// attachEngine is what the Engine knows of one container on the network
// sb-x-replica. Like the Engine, it refuses a second endpoint of the same name
// with one and the same answer, whoever has the first.
type attachEngine struct {
	names   []string // of the container's endpoint; nil when it has none
	address string
	taken   bool     // an endpoint of the container's name that is not the container's
	asked   []string // the last part of each request's path
}

func (e *attachEngine) serve(w http.ResponseWriter, r *http.Request) {
	what := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
	e.asked = append(e.asked, what)
	var body struct{ EndpointConfig EndpointConfig }
	json.NewDecoder(r.Body).Decode(&body)
	switch what {
	case "connect":
		if e.names != nil || e.taken {
			w.WriteHeader(403)
			io.WriteString(w, `{"message":"endpoint with name self already exists in network sb-x-replica"}`)
			return
		}
		e.names, e.address = body.EndpointConfig.Aliases, "172.20.0.2"
	case "disconnect":
		e.names, e.address = nil, ""
	case "json":
		networks := map[string]any{"bridge": map[string]any{"IPAddress": "172.17.0.2"}}
		if e.names != nil {
			networks["sb-x-replica"] = map[string]any{"Aliases": e.names, "IPAddress": e.address}
		}
		json.NewEncoder(w).Encode(map[string]any{"Id": "self", "NetworkSettings": map[string]any{"Networks": networks}})
	}
}

// The Engine sets names only when it attaches a container, and its refusal
// does not say who is attached already.
func TestNetworkConnectAsOfAnAttachedOne(t *testing.T) {
	for name, tc := range map[string]struct {
		engine attachEngine
		asked  []string
		fails  bool
	}{
		"it has the names":            {attachEngine{names: []string{"db-other", "db-source", "5f0c"}, address: "172.20.0.9"}, []string{"connect", "json"}, false},
		"it lacks a name":             {attachEngine{names: []string{"db-other"}, address: "172.20.0.9"}, []string{"connect", "json", "disconnect", "connect"}, false},
		"it has no name":              {attachEngine{names: []string{}, address: "172.20.0.9"}, []string{"connect", "json", "disconnect", "connect"}, false},
		"it is not attached":          {attachEngine{taken: true}, []string{"connect", "json"}, true},
		"it has no address":           {attachEngine{names: []string{"db-source", "db-other"}}, []string{"connect", "json"}, true},
		"it cannot be attached again": {attachEngine{names: []string{"db-other"}, address: "172.20.0.9", taken: true}, []string{"connect", "json", "disconnect", "connect"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			e := tc.engine
			err := engineOf(t, e.serve).NetworkConnectAs(context.Background(), "sb-x-replica", "self", "db-source", "db-other")
			if (err != nil) != tc.fails {
				t.Errorf("err = %v", err)
			}
			if !slices.Equal(e.asked, tc.asked) {
				t.Errorf("requests = %v, want %v", e.asked, tc.asked)
			}
			if !tc.fails && !(slices.Contains(e.names, "db-source") && slices.Contains(e.names, "db-other")) {
				t.Errorf("it is attached as %v", e.names)
			}
		})
	}
	t.Run("nobody can say", func(t *testing.T) {
		c := engineOf(t, func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(403)
			io.WriteString(w, `{"message":"endpoint with name self already exists in network sb-x-replica"}`)
		})
		if err := c.NetworkConnectAs(context.Background(), "sb-x-replica", "self", "db-source"); err == nil {
			t.Error("no error")
		}
		// NetworkConnect asks for no name, and runs on every scan.
		if err := c.NetworkConnect(context.Background(), "sb-x-replica", "self", ""); err != nil {
			t.Errorf("without names: %v", err)
		}
	})
}

// The Engine answers a stop only once the container has ended. It kills one
// that outlives its grace, which can take 14 seconds more; a signal that
// fails counts as a grace of 2.
func TestContainerStopWaitsLongerThanTheGrace(t *testing.T) {
	for _, tc := range []struct {
		grace time.Duration
		sent  string
	}{
		{30 * time.Second, "t=30"},
		{1500 * time.Millisecond, "t=2"}, // whole seconds, and never less than asked for
		{0, "t=0"},
		{-time.Second, "t=0"}, // -1 would be a wait without an end
	} {
		t.Run(tc.grace.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var request, query string
				c := pipeEngineOf(t, func(w http.ResponseWriter, r *http.Request) {
					request, query = r.Method+" "+r.URL.Path, r.URL.RawQuery
					lasts(r, max(tc.grace, 2*time.Second)+14*time.Second)
					w.WriteHeader(204)
				})
				if err := c.ContainerStop(t.Context(), "sb-x-db", tc.grace); err != nil {
					t.Error(err)
				}
				if request != "POST /v1.45/containers/sb-x-db/stop" || query != tc.sent {
					t.Errorf("request = %s ? %s, want ? %s", request, query, tc.sent)
				}
			})
		})
	}
}

func TestContainerStopEndsWithoutTheEngine(t *testing.T) {
	hangs := func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	t.Run("a while after the grace", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, start := pipeEngineOf(t, hangs), time.Now()
			err := c.ContainerStop(t.Context(), "sb-x-db", 30*time.Second)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("err = %v", err)
			}
			if took := time.Since(start); took <= 30*time.Second || took > time.Minute {
				t.Errorf("it took %s", took)
			}
		})
	})
	t.Run("with its context", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			c, start := pipeEngineOf(t, hangs), time.Now()
			ctx, cancel := context.WithCancel(t.Context())
			time.AfterFunc(3*time.Second, cancel)
			if err := c.ContainerStop(ctx, "sb-x-db", 30*time.Second); !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
			if took := time.Since(start); took != 3*time.Second {
				t.Errorf("it took %s", took)
			}
		})
	})
}

func TestContainerStopOfAStoppedOne(t *testing.T) {
	status, answer := 0, ""
	c := engineOf(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, answer)
	})
	status = 304
	if err := c.ContainerStop(context.Background(), "sb-x-db", time.Second); err != nil {
		t.Errorf("one that has ended: %v", err)
	}
	if err := c.ContainerStop(context.Background(), "", time.Second); err == nil {
		t.Error("one without a name has ended")
	}
	status, answer = 404, `{"message":"No such container: sb-x-db"}`
	if err := c.ContainerStop(context.Background(), "sb-x-db", time.Second); err != nil {
		t.Errorf("one that is gone: %v", err)
	}
	status, answer = 500, `{"message":"cannot stop container"}`
	if err := c.ContainerStop(context.Background(), "sb-x-db", time.Second); err == nil || !strings.Contains(err.Error(), "cannot stop container") {
		t.Errorf("one that does not stop: %v", err)
	}
}

func TestContainerWaitLastsAsLongAsTheContainer(t *testing.T) {
	for _, early := range []bool{true, false} { // the Engine sends its header at once, a proxy may keep it
		synctest.Test(t, func(t *testing.T) {
			var request, query string
			c, start := pipeEngineOf(t, func(w http.ResponseWriter, r *http.Request) {
				request, query = r.Method+" "+r.URL.Path, r.URL.RawQuery
				if early {
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
				}
				lasts(r, 9*time.Hour)
				io.WriteString(w, `{"StatusCode":7}`)
			}), time.Now()
			exit, err := c.ContainerWait(t.Context(), "sb-x-init")
			if exit != 7 || err != nil || time.Since(start) != 9*time.Hour {
				t.Errorf("early header %v: exit %d, %v after %s", early, exit, err, time.Since(start))
			}
			if request != "POST /v1.45/containers/sb-x-init/wait" || query != "condition=not-running" {
				t.Errorf("request = %s ? %s", request, query)
			}
		})
	}
}

func TestContainerWaitEndsWithItsContext(t *testing.T) {
	for _, early := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			hungUp := false
			c, start := pipeEngineOf(t, func(w http.ResponseWriter, r *http.Request) {
				if early {
					w.WriteHeader(200)
					w.(http.Flusher).Flush()
				}
				<-r.Context().Done()
				hungUp = true
			}), time.Now()
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			exit, err := c.ContainerWait(ctx, "sb-x-init")
			if exit != -1 || !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != time.Minute {
				t.Errorf("early header %v: exit %d, %v after %s", early, exit, err, time.Since(start))
			}
			synctest.Wait()
			if !hungUp {
				t.Errorf("early header %v: the connection stayed open", early)
			}
		})
	}
}

// Whatever does not name an exit code is an error, never the code 0.
func TestContainerWaitAnswers(t *testing.T) {
	status, answer := 200, ""
	c := engineOf(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		io.WriteString(w, answer)
	})
	for ok, want := range map[string]int{
		`{"StatusCode":0,"Error":null}`:                0,
		`{"StatusCode":137,"Error":{"Message":""}}`:    137,
		`{"StatusCode":1,"Later":{"Added":["field"]}}`: 1,
	} {
		answer = ok
		if exit, err := c.ContainerWait(context.Background(), "c1"); exit != want || err != nil {
			t.Errorf("%s: exit %d, %v", answer, exit, err)
		}
	}
	for _, answer = range []string{``, `{}`, `{"StatusCode":0`, `{"StatusCode":null}`, `{"StatusCode":0,"Error":{"Message":"the wait broke off"}}`} {
		if exit, err := c.ContainerWait(context.Background(), "c1"); exit != -1 || err == nil {
			t.Errorf("%q: exit %d, %v", answer, exit, err)
		}
	}
	status, answer = 404, `{"message":"No such container: c1"}`
	if exit, err := c.ContainerWait(context.Background(), "c1"); exit != -1 || !errors.Is(err, errNotFound) {
		t.Errorf("one that is gone: exit %d, %v", exit, err)
	}
}

func TestInspectHasAddressAndStart(t *testing.T) {
	answer := ""
	c := engineOf(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, answer) })
	inspect := func() Inspect {
		t.Helper()
		in, err := c.ContainerInspect(context.Background(), "c1")
		if err != nil {
			t.Fatal(err)
		}
		return in
	}

	answer = `{"Id":"c1","State":{"Status":"running","Running":true,"ExitCode":0,"StartedAt":"2026-12-22T19:05:11.123456789Z","FinishedAt":"0001-01-01T00:00:00Z"},
		"NetworkSettings":{"IPAddress":"","Networks":{"sb-x":{"Aliases":["db"],"IPAddress":"172.20.0.3","IPPrefixLen":16,"MacAddress":"02:42:ac:14:00:03"}}}}`
	in := inspect()
	if want := time.Date(2026, 12, 22, 19, 5, 11, 123456789, time.UTC); !in.State.StartedAt.Equal(want) || !in.State.Running {
		t.Errorf("state = %+v, want a start at %s", in.State, want)
	}
	if ep := in.NetworkSettings.Networks["sb-x"]; ep.IPAddress != "172.20.0.3" || ep.MacAddress != "02:42:ac:14:00:03" {
		t.Errorf("endpoint = %+v", ep)
	}

	answer = `{"Id":"c1","State":{"Status":"created","StartedAt":"0001-01-01T00:00:00Z"},"NetworkSettings":{"Networks":{"sb-x":{"IPAddress":""}}}}`
	if in := inspect(); !in.State.StartedAt.IsZero() || in.NetworkSettings.Networks["sb-x"].IPAddress != "" {
		t.Errorf("one that never ran = %+v", in)
	}
	answer = `{"Id":"c1","State":{"Status":"exited","ExitCode":3},"NetworkSettings":{"Networks":{"sb-x":null}}}`
	if in := inspect(); !in.State.StartedAt.IsZero() || in.State.ExitCode != 3 {
		t.Errorf("an answer without the fields = %+v", in)
	}
}

// Every container of an instance is created with this body: a field that is
// not used must not show in it.
func TestCreateBodyWithoutEntrypointIsUnchanged(t *testing.T) {
	full := CreateBody{
		Image: "mysql@sha256:00", Hostname: "db", User: "1000:1000", Env: []string{"A=b"}, Cmd: []string{"mysqld"},
		WorkingDir: "/var/lib/mysql", Labels: map[string]string{"io.sitebin.managed": "true"},
		HostConfig: HostConfig{
			Memory: 1, MemorySwap: 2, NanoCpus: 3, PidsLimit: 4, CapDrop: []string{"ALL"}, SecurityOpt: []string{"no-new-privileges:true"},
			ReadonlyRootfs: true, Tmpfs: map[string]string{"/tmp": "size=64m"},
			Mounts:        []Mount{{Type: "volume", Source: "data", Target: "/data", ReadOnly: true, VolumeOptions: &VolumeOptions{NoCopy: true, Subpath: "db"}}},
			RestartPolicy: RestartPolicy{Name: "unless-stopped"},
			LogConfig:     LogConfig{Type: "json-file", Config: map[string]string{"max-file": "2"}},
			NetworkMode:   "sb-x", Runtime: "runsc", Init: true,
		},
		NetworkingConfig: &NetworkingConfig{EndpointsConfig: map[string]EndpointConfig{"sb-x": {Aliases: []string{"db"}}, "sb-y": {}}},
	}
	for want, b := range map[string]CreateBody{
		`{"Image":"","HostConfig":{"RestartPolicy":{"Name":""},"LogConfig":{"Type":""}}}`: {},
		`{"Image":"mysql@sha256:00","Hostname":"db","User":"1000:1000","Env":["A=b"],"Cmd":["mysqld"],"WorkingDir":"/var/lib/mysql","Labels":{"io.sitebin.managed":"true"},"HostConfig":{"Memory":1,"MemorySwap":2,"NanoCpus":3,"PidsLimit":4,"CapDrop":["ALL"],"SecurityOpt":["no-new-privileges:true"],"ReadonlyRootfs":true,"Tmpfs":{"/tmp":"size=64m"},"Mounts":[{"Type":"volume","Source":"data","Target":"/data","ReadOnly":true,"VolumeOptions":{"NoCopy":true,"Subpath":"db"}}],"RestartPolicy":{"Name":"unless-stopped"},"LogConfig":{"Type":"json-file","Config":{"max-file":"2"}},"NetworkMode":"sb-x","Runtime":"runsc","Init":true},"NetworkingConfig":{"EndpointsConfig":{"sb-x":{"Aliases":["db"]},"sb-y":{}}}}`: full,
	} {
		got, err := json.Marshal(b)
		if err != nil || string(got) != want {
			t.Errorf("the create body changed (%v):\n got %s\nwant %s", err, got, want)
		}
	}
}
