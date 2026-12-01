//go:build ee

package cluster

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"
)

// DefaultListen is where the cluster listener binds unless told otherwise.
const DefaultListen = ":7443"

// Config is the cluster environment. Join and JoinToken are empty on a node
// that is not joining.
type Config struct {
	Listen, Address, Name, Join, JoinToken string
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
