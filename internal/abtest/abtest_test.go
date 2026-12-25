package abtest

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"testing"
)

func TestNewID(t *testing.T) {
	shape := regexp.MustCompile(`^[a-z0-9]{6}$`)
	seen := map[string]bool{}
	var all strings.Builder
	for range 1000 {
		id := NewID()
		if !shape.MatchString(id) {
			t.Fatalf("NewID() = %q", id)
		}
		seen[id] = true
		all.WriteString(id)
	}
	if len(seen) < 990 {
		t.Fatalf("1000 ids, only %d different", len(seen))
	}
	for _, c := range "abcdefghijklmnopqrstuvwxyz0123456789" {
		if !strings.ContainsRune(all.String(), c) {
			t.Errorf("%q is in none of 1000 ids", c)
		}
	}
}

// The bucket is a promise between nodes and between releases: another value
// for the same visitor would change their version while a test runs.
func TestBucket(t *testing.T) {
	for _, tc := range []struct {
		id, network string
		want        int
	}{
		{"k3x9ab", "203.0.113.7", 0},
		{"k3x9ab", "203.0.113.8", 46},
		{"k3x9ab", "198.51.100.23", 34},
		{"k3x9ab", "2001:db8:1:2::/64", 5},
		{"k3x9ab", "2001:db8:1:3::/64", 3},
		{"q7m2zd", "203.0.113.7", 97},
		{"q7m2zd", "203.0.113.8", 59},
	} {
		if got := Bucket(tc.id, tc.network); got != tc.want {
			t.Errorf("Bucket(%q, %q) = %d, want %d", tc.id, tc.network, got, tc.want)
		}
	}
}

func TestPick(t *testing.T) {
	for _, tc := range []struct {
		network string // bucket 0, 46 and 5
		share   int
		want    string
	}{
		{"203.0.113.7", 10, KeyB},
		{"203.0.113.7", 0, KeyA},
		{"203.0.113.8", 20, KeyA},
		{"203.0.113.8", 46, KeyA},
		{"203.0.113.8", 47, KeyB},
		{"203.0.113.8", 50, KeyB},
		{"2001:db8:1:2::/64", 10, KeyB},
	} {
		if got := Pick("k3x9ab", tc.network, tc.share); got != tc.want {
			t.Errorf("Pick(%q, share %d) = %q, want %q", tc.network, tc.share, got, tc.want)
		}
	}
}

func TestPickSplitsByShare(t *testing.T) {
	for share, want := range map[int]float64{10: 9.99, 20: 20.07, 50: 50.10} {
		n := 0
		for i := range 1 << 16 {
			if Pick("k3x9ab", fmt.Sprintf("10.0.%d.%d", i>>8, i&0xff), share) == KeyB {
				n++
			}
		}
		if got := 100 * float64(n) / (1 << 16); math.Abs(got-want) > 0.01 {
			t.Errorf("share %d: %.4f %% of the addresses get B, want %.2f", share, got, want)
		}
	}
}

func TestStamp(t *testing.T) {
	if got := Stamp("k3x9ab", KeyB); got != "k3x9ab:b" {
		t.Fatalf("Stamp = %q", got)
	}
	for _, s := range []string{"k3x9ab:a", "k3x9ab:b", "000000:z", Stamp(NewID(), KeyA)} {
		if !ValidStamp(s) {
			t.Errorf("ValidStamp(%q) = false", s)
		}
	}
	for _, s := range []string{"", ":", "b", "k3x9ab", "k3x9ab:", ":b", "k3x9a:b", "k3x9abc:b", "K3x9ab:b", "k3x9ab:B",
		"k3x9ab:1", "k3x9ab:bb", "k3x9ab:b\n", " k3x9ab:b", "k3x9ab;b", "k3x9äb:b"} {
		if ValidStamp(s) {
			t.Errorf("ValidStamp(%q) = true", s)
		}
	}
}
