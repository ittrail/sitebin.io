package ext

import "testing"

// plainProvider is a provider that implements none of the cluster seams.
type plainProvider struct{ Provider }

// plainHost is a host that implements none of the cluster seams.
type plainHost struct{ Host }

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
