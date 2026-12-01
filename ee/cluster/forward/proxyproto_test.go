//go:build ee

package forward

import (
	"bufio"
	"bytes"
	"encoding/hex"
	"io"
	"net/netip"
	"strings"
	"testing"
)

// unhex is a golden byte string written as spaced hex.
func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

const proxySigHex = "0d0a0d0a 000d0a51 5549540a"

func TestProxyV2Bytes(t *testing.T) {
	rows := []struct {
		name     string
		src, dst string
		want     string
	}{
		{"TCP4", "203.0.113.7:0", "127.0.0.1:8480",
			proxySigHex + " 21 11 000c  cb007107 7f000001 0000 2120"},
		{"TCP6", "[2001:db8::7]:0", "[::1]:8480",
			proxySigHex + " 21 21 0024  20010db8000000000000000000000007 00000000000000000000000000000001 0000 2120"},
		// A visitor address the follower wrote in its IPv6 spelling is IPv4.
		{"a 4-in-6 source is TCP4", "[::ffff:203.0.113.7]:0", "127.0.0.1:8480",
			proxySigHex + " 21 11 000c  cb007107 7f000001 0000 2120"},
		{"ports are big-endian", "198.51.100.8:4711", "127.0.0.1:443",
			proxySigHex + " 21 11 000c  c6336408 7f000001 1267 01bb"},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var b bytes.Buffer
			if err := WriteProxyV2(&b, netip.MustParseAddrPort(row.src), netip.MustParseAddrPort(row.dst)); err != nil {
				t.Fatal(err)
			}
			if want := unhex(t, row.want); !bytes.Equal(b.Bytes(), want) {
				t.Fatalf("WriteProxyV2 wrote\n% x\nwant\n% x", b.Bytes(), want)
			}
		})
	}
}

// A header that cannot say what it is given is never written, not even in
// part.
func TestProxyV2RefusesWhatItCannotCarry(t *testing.T) {
	v4 := netip.MustParseAddrPort("203.0.113.7:0")
	rows := []struct {
		name     string
		src, dst netip.AddrPort
	}{
		{"IPv4 to IPv6", v4, netip.MustParseAddrPort("[::1]:8480")},
		{"IPv6 to IPv4", netip.MustParseAddrPort("[2001:db8::7]:0"), netip.MustParseAddrPort("127.0.0.1:8480")},
		{"no source", netip.AddrPort{}, netip.MustParseAddrPort("127.0.0.1:8480")},
		{"no destination", v4, netip.AddrPort{}},
		{"a zone", netip.AddrPortFrom(netip.MustParseAddr("fe80::1%eth0"), 0), netip.MustParseAddrPort("[::1]:8480")},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			var b bytes.Buffer
			if err := WriteProxyV2(&b, row.src, row.dst); err == nil {
				t.Fatalf("WriteProxyV2(%v, %v) succeeded, want an error", row.src, row.dst)
			}
			if b.Len() != 0 {
				t.Fatalf("WriteProxyV2 wrote % x before refusing", b.Bytes())
			}
		})
	}
}

func TestProxyV2RoundTrip(t *testing.T) {
	for _, pair := range [][2]string{
		{"203.0.113.7:0", "127.0.0.1:8480"},
		{"[2001:db8::7]:0", "[::1]:8480"},
		{"198.51.100.8:65535", "127.0.0.1:1"},
	} {
		src, dst := netip.MustParseAddrPort(pair[0]), netip.MustParseAddrPort(pair[1])
		var b bytes.Buffer
		if err := WriteProxyV2(&b, src, dst); err != nil {
			t.Fatal(err)
		}
		b.WriteString("GET / HTTP/1.1\r\n") // what the connection carries next
		r := bufio.NewReader(&b)
		gotSrc, gotDst, err := ReadProxyV2(r)
		if err != nil {
			t.Fatalf("%v → %v: %v", src, dst, err)
		}
		if gotSrc != src || gotDst != dst {
			t.Errorf("read %v → %v, want %v → %v", gotSrc, gotDst, src, dst)
		}
		if rest, _ := io.ReadAll(r); string(rest) != "GET / HTTP/1.1\r\n" {
			t.Errorf("after the header the reader holds %q, want the request", rest)
		}
	}
}

func TestProxyV2ReadRefuses(t *testing.T) {
	var good bytes.Buffer
	if err := WriteProxyV2(&good, netip.MustParseAddrPort("203.0.113.7:0"), netip.MustParseAddrPort("127.0.0.1:8480")); err != nil {
		t.Fatal(err)
	}
	g := good.Bytes()
	with := func(i int, v byte) []byte {
		b := bytes.Clone(g)
		b[i] = v
		return b
	}
	rows := []struct {
		name string
		in   []byte
	}{
		{"nothing", nil},
		{"a short signature", g[:7]},
		{"a short header", g[:15]},
		{"a short address", g[:len(g)-1]},
		{"a wrong signature", with(3, 'X')},
		{"PROXY v1", []byte("PROXY TCP4 203.0.113.7 127.0.0.1 0 8480\r\n")},
		{"version 1", with(12, 0x11)},
		{"the LOCAL command", with(12, 0x20)},
		{"UDP", with(13, 0x12)},
		{"a unix socket", with(13, 0x31)},
		{"an address block too short for TCP4", with(15, 11)[:16+11]},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			if src, dst, err := ReadProxyV2(bufio.NewReader(bytes.NewReader(row.in))); err == nil {
				t.Fatalf("ReadProxyV2 read %v → %v, want an error", src, dst)
			}
		})
	}
}

// The header may carry TLVs after the addresses; they are read past, never
// left for the request.
func TestProxyV2ReadSkipsTLVs(t *testing.T) {
	b := unhex(t, proxySigHex+" 21 11 0010  cb007107 7f000001 0000 2120 04 0001 00")
	r := bufio.NewReader(io.MultiReader(bytes.NewReader(b), strings.NewReader("next")))
	src, dst, err := ReadProxyV2(r)
	if err != nil {
		t.Fatal(err)
	}
	if src.String() != "203.0.113.7:0" || dst.String() != "127.0.0.1:8480" {
		t.Errorf("read %v → %v", src, dst)
	}
	if rest, _ := io.ReadAll(r); string(rest) != "next" {
		t.Errorf("after the header the reader holds %q, want %q", rest, "next")
	}
}
