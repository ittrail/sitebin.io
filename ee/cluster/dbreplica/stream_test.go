//go:build ee

package dbreplica

import (
	"errors"
	"fmt"
	"testing"
)

type refusal Reason

func (r refusal) Error() string { return "refused" }
func (r refusal) Why() Reason   { return Reason(r) }

func TestReasonOf(t *testing.T) {
	for _, c := range []struct {
		err  error
		want Reason
	}{
		{refusal(ReasonStopped), ReasonStopped},
		{fmt.Errorf("the writer: %w", refusal(ReasonTLSOff)), ReasonTLSOff},
		{errors.New("no route to host"), ReasonNoConnection},
		// It would say that there is nothing wrong.
		{refusal(""), ReasonNoConnection},
	} {
		if got := ReasonOf(c.err); got != c.want {
			t.Errorf("%v: %q, want %q", c.err, got, c.want)
		}
	}
}

func TestStreamUses(t *testing.T) {
	for use, want := range map[StreamUse]bool{StreamReplication: true, StreamChecks: true, "": false, "Checks": false} {
		if use.Valid() != want {
			t.Errorf("%q: %v, want %v", use, use.Valid(), want)
		}
	}
}
