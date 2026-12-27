//go:build ee

package cluster

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ittrail/sitebin.io/internal/caddygen"
)

// DefaultListen is where the cluster listener binds unless told otherwise.
const DefaultListen = ":7443"

// The bounds of SITEBIN_CLUSTER_STALE_AFTER. The smallest: the limit is for
// a writer that is gone, not for a gap between two of its answers. The
// largest: a follower cut off from the writer learns of no
// lock, deletion or expiry, and keeps serving its copy for this long at
// most, so a site locked for abuse never runs on for longer.
const (
	MinStaleAfter = time.Minute
	MaxStaleAfter = 24 * time.Hour
)

// ownPorts are the ports this node's own listeners take, beside the cluster
// listener's: Caddy's, the public backend's, the forward listener's
// (httpapi.ForwardBackend), the internal listener's and the intake's. Boot
// starts the health listener before any of them, so a health address on
// one of them would win it and the node could not start.
func ownPorts() map[int]string {
	ports := map[int]string{
		80:   "Caddy's HTTP listener",
		443:  "Caddy's HTTPS listener",
		8080: "the public backend",
		8081: "the forward listener",
		9000: "the internal listener",
	}
	if p, err := strconv.Atoi(caddygen.IntakePort); err == nil {
		ports[p] = "the intake"
	}
	return ports
}

// Config is the cluster environment. Join and JoinToken are empty on a node
// that is not joining.
type Config struct {
	Listen, Address, Name, Join, JoinToken string
	// HealthListen is where the plain-HTTP health listener a distributor
	// asks binds (SITEBIN_CLUSTER_HEALTH_LISTEN); "" is off, the default.
	HealthListen string
	// StaleAfter is SITEBIN_CLUSTER_STALE_AFTER: with no answer from the
	// writer for longer, a follower leaves the rotation. 0 is
	// DefaultStaleAfter; Boot hands a set value to Options.StaleAfter.
	StaleAfter time.Duration
	// StopGrace is SITEBIN_CLUSTER_STOP_GRACE: how long what is open on this
	// node may still take once it was asked to stop (stopping.go). Unset it
	// is DefaultStopGrace; 0 ends the node at once.
	StopGrace time.Duration
	// ReplicasOff is SITEBIN_CLUSTER_DATABASE_REPLICAS=off (DatabaseReplicasOff).
	ReplicasOff bool
}

// DatabaseReplicasOff reads SITEBIN_CLUSTER_DATABASE_REPLICAS: whether this node
// turns running replicas of the projects' databases off. They are on by default;
// anything but "on" and "off" is an error, because a node on which somebody
// mistyped it would take part in what they meant to end.
func DatabaseReplicasOff(getenv func(string) string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(getenv("SITEBIN_CLUSTER_DATABASE_REPLICAS"))) {
	case "", "on":
		return false, nil
	case "off":
		return true, nil
	}
	return false, errors.New("SITEBIN_CLUSTER_DATABASE_REPLICAS: neither on nor off (on is the default)")
}

// DefaultName is the lowercased host name with every character outside
// [a-z0-9-] replaced by a dash and the dashes trimmed at both ends; "node"
// when that is not a valid name.
func DefaultName() string {
	h, _ := os.Hostname()
	var b strings.Builder
	for _, r := range strings.ToLower(h) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-' {
			b.WriteRune(r)
		} else {
			b.WriteByte('-')
		}
	}
	n := strings.Trim(b.String(), "-")
	if len(n) > 63 {
		n = strings.Trim(n[:63], "-")
	}
	if ValidName(n) != nil {
		return "node"
	}
	return n
}

// LoadMemberConfig reads only what a node that is already a member needs:
// Listen and Address, and Join as given (it is ignored, never validated). The
// join token and the node name are read when joining only: a spent token file
// the operator deleted must not stop a restart.
func LoadMemberConfig(getenv func(string) string) (Config, error) {
	c := Config{
		Listen:  strings.TrimSpace(getenv("SITEBIN_CLUSTER_LISTEN")),
		Address: strings.TrimSpace(getenv("SITEBIN_CLUSTER_ADDRESS")),
		Join:    strings.TrimSpace(getenv("SITEBIN_CLUSTER_JOIN")),
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if err := validListen(c.Listen); err != nil {
		return Config{}, fmt.Errorf("SITEBIN_CLUSTER_LISTEN: %w", err)
	}
	if c.Address != "" {
		if err := ValidAddress(c.Address); err != nil {
			return Config{}, fmt.Errorf("SITEBIN_CLUSTER_ADDRESS: %w", err)
		}
	}
	if err := loadServing(getenv, &c); err != nil {
		return Config{}, err
	}
	return c, nil
}

// LoadConfig reads the SITEBIN_CLUSTER_* variables. Every error names its
// variable and none carries a token.
func LoadConfig(getenv func(string) string) (Config, error) {
	c := Config{
		Listen:  strings.TrimSpace(getenv("SITEBIN_CLUSTER_LISTEN")),
		Address: strings.TrimSpace(getenv("SITEBIN_CLUSTER_ADDRESS")),
		Name:    strings.TrimSpace(getenv("SITEBIN_CLUSTER_NAME")),
		Join:    strings.TrimSpace(getenv("SITEBIN_CLUSTER_JOIN")),
	}
	if c.Listen == "" {
		c.Listen = DefaultListen
	}
	if c.Name == "" {
		c.Name = DefaultName()
	}
	if err := validListen(c.Listen); err != nil {
		return Config{}, fmt.Errorf("SITEBIN_CLUSTER_LISTEN: %w", err)
	}
	if c.Address != "" {
		if err := ValidAddress(c.Address); err != nil {
			return Config{}, fmt.Errorf("SITEBIN_CLUSTER_ADDRESS: %w", err)
		}
	}
	if c.Join != "" {
		if err := ValidAddress(c.Join); err != nil {
			return Config{}, fmt.Errorf("SITEBIN_CLUSTER_JOIN: %w", err)
		}
	}
	if err := ValidName(c.Name); err != nil {
		return Config{}, fmt.Errorf("SITEBIN_CLUSTER_NAME: %w", err)
	}
	if err := loadServing(getenv, &c); err != nil {
		return Config{}, err
	}
	tok := strings.TrimSpace(getenv("SITEBIN_CLUSTER_JOIN_TOKEN"))
	file := strings.TrimSpace(getenv("SITEBIN_CLUSTER_JOIN_TOKEN_FILE"))
	switch {
	case tok != "" && file != "":
		return Config{}, fmt.Errorf("SITEBIN_CLUSTER_JOIN_TOKEN and SITEBIN_CLUSTER_JOIN_TOKEN_FILE are both set; use one")
	case file != "":
		b, err := os.ReadFile(file)
		if err != nil {
			return Config{}, fmt.Errorf("SITEBIN_CLUSTER_JOIN_TOKEN_FILE: cannot read the file: %w", err)
		}
		tok = strings.TrimSpace(string(b))
	}
	c.JoinToken = tok
	return c, nil
}

// loadServing reads what a node needs to serve behind a distributor, the
// same for a joining node and a member: the health listener, on a port of
// its own, the staleness limit and the stop grace; and whether it has database
// replicas. c.Listen is already valid.
func loadServing(getenv func(string) string, c *Config) error {
	c.HealthListen = strings.TrimSpace(getenv("SITEBIN_CLUSTER_HEALTH_LISTEN"))
	if c.HealthListen != "" {
		if err := validListen(c.HealthListen); err != nil {
			return fmt.Errorf("SITEBIN_CLUSTER_HEALTH_LISTEN: %w", err)
		}
		port := listenPort(c.HealthListen)
		owner, taken := ownPorts()[port]
		if port == listenPort(c.Listen) {
			owner, taken = "the cluster listener (SITEBIN_CLUSTER_LISTEN)", true
		}
		if taken {
			return fmt.Errorf("SITEBIN_CLUSTER_HEALTH_LISTEN: port %d is taken by %s on this node; give the health listener a port of its own", port, owner)
		}
	}
	if s := strings.TrimSpace(getenv("SITEBIN_CLUSTER_STALE_AFTER")); s != "" {
		d, err := time.ParseDuration(s)
		if err != nil {
			return errors.New("SITEBIN_CLUSTER_STALE_AFTER: not a duration (such as 30m or 2h)")
		}
		if d < MinStaleAfter {
			return fmt.Errorf("SITEBIN_CLUSTER_STALE_AFTER: %s is shorter than the smallest, %s", s, shortDuration(MinStaleAfter))
		}
		if d > MaxStaleAfter {
			return fmt.Errorf("SITEBIN_CLUSTER_STALE_AFTER: %s is longer than the largest, %s: a follower cut off from the writer would serve locked, deleted or expired sites for that long", s, shortDuration(MaxStaleAfter))
		}
		c.StaleAfter = d
	}
	c.StopGrace = DefaultStopGrace
	if s := strings.TrimSpace(getenv("SITEBIN_CLUSTER_STOP_GRACE")); s != "" {
		d, err := time.ParseDuration(s)
		switch {
		case err != nil:
			return errors.New("SITEBIN_CLUSTER_STOP_GRACE: not a duration (such as 90s or 5m; 0 ends the node at once)")
		case d != 0 && d < MinStopGrace:
			return fmt.Errorf("SITEBIN_CLUSTER_STOP_GRACE: %s is shorter than the smallest, %s; 0 ends the node at once", s, shortDuration(MinStopGrace))
		case d > MaxStopGrace:
			return fmt.Errorf("SITEBIN_CLUSTER_STOP_GRACE: %s is longer than the largest, %s", s, shortDuration(MaxStopGrace))
		}
		c.StopGrace = d
	}
	var err error
	c.ReplicasOff, err = DatabaseReplicasOff(getenv)
	return err
}

// shortDuration writes d without its trailing zero units: 24h, 1m, 1h30m.
func shortDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

func validListen(s string) error {
	_, port, err := net.SplitHostPort(s)
	if err != nil {
		return errors.New("not a host:port (the host may be empty)")
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return errors.New("the port is not from 1 to 65535")
	}
	return nil
}

// listenPort is the port of an address validListen accepted.
func listenPort(s string) int {
	_, port, _ := net.SplitHostPort(s)
	n, _ := strconv.Atoi(port)
	return n
}
