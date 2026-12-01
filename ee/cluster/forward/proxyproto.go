//go:build ee

package forward

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/netip"
)

// proxySignature opens every PROXY protocol v2 header.
var proxySignature = []byte("\r\n\r\n\x00\r\nQUIT\n")

const (
	proxyV2Command = 0x21 // version 2, command PROXY
	proxyTCP4      = 0x11 // AF_INET, STREAM
	proxyTCP6      = 0x21 // AF_INET6, STREAM
	proxyTCP4Len   = 2*4 + 2*2
	proxyTCP6Len   = 2*16 + 2*2
)

var (
	errProxyAddress = errors.New("forward: a PROXY header needs two IP addresses without a zone")
	errProxyFamily  = errors.New("forward: a PROXY header's two addresses must be of one family")
)

// WriteProxyV2 writes a PROXY protocol v2 header for a TCP connection from
// src to dst, in one write. The addresses are unmapped first, so a 4-in-6
// address is TCP4, and then must be of one family. A header that cannot say
// what it is given (no address, a zone, two families) is an error, and
// nothing is written.
func WriteProxyV2(w io.Writer, src, dst netip.AddrPort) error {
	s, d := src.Addr().Unmap(), dst.Addr().Unmap()
	if !s.IsValid() || !d.IsValid() || s.Zone() != "" || d.Zone() != "" {
		return errProxyAddress
	}
	if s.Is4() != d.Is4() {
		return errProxyFamily
	}
	b := make([]byte, 0, len(proxySignature)+4+proxyTCP6Len)
	b = append(b, proxySignature...)
	b = append(b, proxyV2Command)
	if s.Is4() {
		b = append(b, proxyTCP4)
		b = binary.BigEndian.AppendUint16(b, proxyTCP4Len)
		s4, d4 := s.As4(), d.As4()
		b = append(append(b, s4[:]...), d4[:]...)
	} else {
		b = append(b, proxyTCP6)
		b = binary.BigEndian.AppendUint16(b, proxyTCP6Len)
		s16, d16 := s.As16(), d.As16()
		b = append(append(b, s16[:]...), d16[:]...)
	}
	b = binary.BigEndian.AppendUint16(b, src.Port())
	b = binary.BigEndian.AppendUint16(b, dst.Port())
	_, err := w.Write(b)
	return err
}

// ReadProxyV2 reads a PROXY protocol v2 header for a TCP connection off r
// and returns its addresses, leaving r at the first byte after it. TLVs
// after the addresses are read past. Anything else (a short or wrong
// signature, another version, the LOCAL command, a family that is not TCP
// over IPv4 or IPv6) is an error. For tests and the in-process edge, which
// stand in for Caddy.
func ReadProxyV2(r *bufio.Reader) (src, dst netip.AddrPort, err error) {
	var hdr [16]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return src, dst, fmt.Errorf("forward: reading a PROXY header: %w", err)
	}
	if !bytes.Equal(hdr[:12], proxySignature) {
		return src, dst, errors.New("forward: no PROXY v2 signature")
	}
	if hdr[12] != proxyV2Command {
		return src, dst, fmt.Errorf("forward: PROXY version and command %#x, want %#x", hdr[12], proxyV2Command)
	}
	need := proxyTCP4Len
	switch hdr[13] {
	case proxyTCP4:
	case proxyTCP6:
		need = proxyTCP6Len
	default:
		return src, dst, fmt.Errorf("forward: PROXY family %#x is not TCP over IPv4 or IPv6", hdr[13])
	}
	n := int(binary.BigEndian.Uint16(hdr[14:]))
	if n < need {
		return src, dst, fmt.Errorf("forward: a PROXY address block of %d bytes, want at least %d", n, need)
	}
	body := make([]byte, n)
	if _, err := io.ReadFull(r, body); err != nil {
		return src, dst, fmt.Errorf("forward: reading a PROXY header: %w", err)
	}
	var s, d netip.Addr
	if need == proxyTCP4Len {
		s, d = netip.AddrFrom4([4]byte(body[0:4])), netip.AddrFrom4([4]byte(body[4:8]))
	} else {
		s, d = netip.AddrFrom16([16]byte(body[0:16])), netip.AddrFrom16([16]byte(body[16:32]))
	}
	ports := body[need-4 : need]
	return netip.AddrPortFrom(s, binary.BigEndian.Uint16(ports[0:2])), netip.AddrPortFrom(d, binary.BigEndian.Uint16(ports[2:4])), nil
}
