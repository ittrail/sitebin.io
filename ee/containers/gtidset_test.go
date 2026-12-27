//go:build ee

package containers

import (
	"strings"
	"testing"
)

const (
	uuidOne = "3e11fa47-71ca-11e1-9e33-c80aa9429562"
	uuidTwo = "4c22fb58-71ca-11e1-9e33-c80aa9429563"
	markOne = "5b17eb1d-0a0a-8a0a-8a0a-0a0a0a0a0a0a"
	markTwo = "5b17eb1d-0b0b-8b0b-8b0b-0b0b0b0b0b0b"
)

func mustSet(t *testing.T, s string) gtidSet {
	t.Helper()
	g, err := parseGTIDs(s)
	if err != nil {
		t.Fatalf("%q: %v", s, err)
	}
	return g
}

func TestAGTIDSetIsReadAsMySQLWritesIt(t *testing.T) {
	for in, want := range map[string]string{
		"":                      "",
		" \n":                   "",
		uuidOne + ":1":          uuidOne + ":1",
		uuidOne + ":1-1":        uuidOne + ":1",
		uuidOne + ":1-5:7:9-12": uuidOne + ":1-5:7:9-12",
		uuidOne + ":7:1-5:6":    uuidOne + ":1-7",
		uuidOne + ":1-5:3-9":    uuidOne + ":1-9",
		uuidTwo + ":1-3,\n" + strings.ToUpper(uuidOne) + ":1-2": uuidOne + ":1-2," + uuidTwo + ":1-3",
		uuidOne + ":1-2," + uuidOne + ":3-4":                    uuidOne + ":1-4",
		uuidOne + ":1-5:tag:1-3:Other_2:4":                      uuidOne + ":1-5:other_2:4:tag:1-3",
		uuidOne + ":tag:1-3":                                    uuidOne + ":tag:1-3",
		uuidOne + ":1-9223372036854775806":                      uuidOne + ":1-9223372036854775806",
	} {
		if got := mustSet(t, in).String(); got != want {
			t.Errorf("%q is read as %q, want %q", in, got, want)
		}
	}
	// None of these may pass for a set, least of all for an empty one.
	for _, bad := range []string{
		"NULL", "0", uuidOne, uuidOne + ":", uuidOne + ":0", uuidOne + ":5-1", uuidOne + ":1-", uuidOne + ":-5",
		uuidOne + ":1-99999999999999999999", uuidOne + ":tag", uuidOne + ":1:tag", uuidOne + ":1:tag:", uuidOne + ":1-5:9tag:1",
		uuidOne[1:] + ":1", "x" + uuidOne[1:] + ":1", uuidOne + ":1;", ":1-5", uuidOne + ":+1", uuidOne + ":1-2-3",
	} {
		if g, err := parseGTIDs(bad); err == nil {
			t.Errorf("%q is read as %q", bad, g)
		} else if strings.Contains(err.Error(), uuidOne) {
			t.Errorf("the error quotes what a container said: %v", err)
		}
	}
}

func TestGTIDSetsAreCompared(t *testing.T) {
	for _, c := range []struct {
		a, b string
		has  bool   // a has all of b
		less string // a without b
	}{
		{"", "", true, ""},
		{uuidOne + ":1-5", "", true, uuidOne + ":1-5"},
		{"", uuidOne + ":1", false, ""},
		{uuidOne + ":1-5", uuidOne + ":1-5", true, ""},
		{uuidOne + ":1-5", uuidOne + ":2-4", true, uuidOne + ":1:5"},
		{uuidOne + ":1-5", uuidOne + ":5-6", false, uuidOne + ":1-4"},
		{uuidOne + ":1-5:8-9", uuidOne + ":4-8", false, uuidOne + ":1-3:9"},
		{uuidOne + ":1-9", uuidOne + ":1-2:4:8-9", true, uuidOne + ":3:5-7"},
		{uuidOne + ":1-5", uuidTwo + ":1", false, uuidOne + ":1-5"},
		{uuidOne + ":1-5," + uuidTwo + ":1-2", uuidTwo + ":1", true, uuidOne + ":1-5," + uuidTwo + ":2"},
		// A tag's numbers are its own.
		{uuidOne + ":1-5", uuidOne + ":tag:1", false, uuidOne + ":1-5"},
		{uuidOne + ":1-5:tag:1-4", uuidOne + ":tag:2", true, uuidOne + ":1-5:tag:1:3-4"},
	} {
		a, b := mustSet(t, c.a), mustSet(t, c.b)
		if a.has(b) != c.has {
			t.Errorf("%q has %q: %v", c.a, c.b, !c.has)
		}
		if got := a.without(b).String(); got != c.less {
			t.Errorf("%q without %q is %q, want %q", c.a, c.b, got, c.less)
		}
		if a.String() != mustSet(t, c.a).String() || b.String() != mustSet(t, c.b).String() {
			t.Errorf("%q or %q was changed", c.a, c.b)
		}
	}
}

func TestMarksAreNoChanges(t *testing.T) {
	g := mustSet(t, markOne+":1-7,"+uuidOne+":1-5,"+markTwo+":3")
	if got := g.changes().String(); got != uuidOne+":1-5" {
		t.Errorf("without the marks it is %q", got)
	}
	if n := g.highest(markOne); n != 7 {
		t.Errorf("the highest mark is %d", n)
	}
	if n := g.highest(strings.ToUpper(markTwo)); n != 3 {
		t.Errorf("in capitals the highest mark is %d", n)
	}
	if n := mustSet(t, uuidOne+":1").highest(markOne); n != 0 {
		t.Errorf("a set without the mark: %d", n)
	}
	if !g.holds(markOne, 7) || g.holds(markOne, 8) || g.holds(markTwo, 1) {
		t.Error("one mark is looked for wrongly")
	}
}
