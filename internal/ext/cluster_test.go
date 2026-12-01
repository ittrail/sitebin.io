package ext

import (
	"context"
	"testing"
)

// plainProvider is a provider that implements none of the cluster seams.
type plainProvider struct{ Provider }

// plainHost is a host that implements none of the cluster seams.
type plainHost struct{ Host }

// plainNode is a cluster node with ClusterNode's methods alone.
type plainNode struct{}

func (plainNode) Follower() bool     { return false }
func (plainNode) InRotation() bool   { return true }
func (plainNode) Serves(string) bool { return true }

// gatedNode is plainNode with the writer gate.
type gatedNode struct{ plainNode }

func (gatedNode) Writer() bool { return true }
func (gatedNode) AdmitWrite(context.Context) (Admission, func()) {
	return AdmitHere, func() {}
}

// ClusterWriter is optional on ClusterNode: a node without its methods
// is still a ClusterNode, and asserts as no ClusterWriter, so the core keeps
// a plain node's answers for it. A node with them asserts. The admissions are three
// distinct values, AdmitHere the zero one.
func TestClusterWriterIsOptional(t *testing.T) {
	var n ClusterNode = plainNode{}
	if _, ok := n.(ClusterWriter); ok {
		t.Error("a node without the writer gate's methods asserts as a ClusterWriter")
	}
	var none ClusterNode // no node at all
	if _, ok := none.(ClusterWriter); ok {
		t.Error("no node asserts as a ClusterWriter")
	}
	n = gatedNode{}
	g, ok := n.(ClusterWriter)
	if !ok {
		t.Fatal("a node with the writer gate's methods does not assert as a ClusterWriter")
	}
	if a, done := g.AdmitWrite(context.Background()); a != AdmitHere || done == nil {
		t.Errorf("AdmitWrite = %v, done nil %v", a, done == nil)
	}
	var zero Admission
	if zero != AdmitHere || AdmitHere == AdmitForward || AdmitForward == AdmitRefuse || AdmitHere == AdmitRefuse {
		t.Errorf("admissions: here %d forward %d refuse %d, zero %d", AdmitHere, AdmitForward, AdmitRefuse, zero)
	}
}

// The cluster seams are optional: with no provider registered (the community
// build) every assertion fails and nothing panics, so the core runs as a
// single instance. A provider or a host that does not implement one is the
// same answer.
func TestClusterSeamsInert(t *testing.T) {
	saved, had := Get()
	Reset()
	t.Cleanup(func() {
		Reset()
		if had {
			Register(saved)
		}
	})

	p, ok := Get()
	if ok || p != nil {
		t.Fatalf("Get() = %v, %v with nothing registered", p, ok)
	}
	var h Host // what a core without a host would hand on
	for _, c := range []struct {
		name string
		p    Provider
		h    Host
	}{
		{"no provider", p, h},
		{"a provider without the seams", plainProvider{}, plainHost{}},
	} {
		if _, ok := c.p.(ClusterBooter); ok {
			t.Errorf("%s: asserts as a ClusterBooter", c.name)
		}
		if _, ok := c.p.(ClusterProvider); ok {
			t.Errorf("%s: asserts as a ClusterProvider", c.name)
		}
		if _, ok := c.p.(CLIWriteGate); ok {
			t.Errorf("%s: asserts as a CLIWriteGate", c.name)
		}
		if _, ok := c.h.(ClusterHost); ok {
			t.Errorf("%s: its host asserts as a ClusterHost", c.name)
		}
	}
}
