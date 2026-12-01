package ext

import (
	"context"
	"errors"
	"io"
)

// CommandProvider is OPTIONAL: the core asserts it on the registered
// Provider, and a Provider without it adds no command group. A group is the
// first word after `sitebin` (for example `cluster`). The core never
// interprets a group's arguments; it hands everything after the group name to
// Command.Run unchanged.
type CommandProvider interface {
	Command(name string) (Command, bool)
}

// Command is one CLI group an extension adds.
type Command struct {
	Usage string // printed on stderr when Run returns an error wrapping ErrUsage
	// Run receives the arguments after the group name.
	Run func(ctx context.Context, env CommandEnv, args []string) error
}

// CommandEnv is what a command may touch, so tests can replace all of it.
type CommandEnv struct {
	DataDir string
	Getenv  func(string) string
	Stdin   io.Reader
	Stdout  io.Writer
	Stderr  io.Writer
}

// ErrUsage is wrapped by a command that was called wrongly: the core prints
// Command.Usage and exits 2.
var ErrUsage = errors.New("ext: usage")

// Booter is OPTIONAL, asserted on the registered Provider. Boot runs first in
// `sitebin run`, before the store, .secret or any listener. nil means go on;
// an error aborts the start. It may block until ctx ends (the core then
// starts nothing else).
type Booter interface {
	Boot(ctx context.Context, dataDir string) error
}
