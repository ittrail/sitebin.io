package porttest

import (
	"net"
	"net/netip"
	"sync"
	"syscall"
)

// winsock starts Windows' socket library, which package net otherwise does
// before its first socket.
var winsock = sync.OnceValue(func() error {
	var d syscall.WSAData
	return syscall.WSAStartup(0x202, &d)
})

// bind binds a socket to addr, an IPv4 address with its port, and answers
// the address it got and what closes the socket.
func bind(addr string) (string, func(), error) {
	at, err := netip.ParseAddrPort(addr)
	if err != nil {
		return "", nil, err
	}
	if err := winsock(); err != nil {
		return "", nil, err
	}
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		return "", nil, err
	}
	free := func() { syscall.Closesocket(s) }
	if err := syscall.Bind(s, &syscall.SockaddrInet4{Addr: at.Addr().As4(), Port: int(at.Port())}); err != nil {
		free()
		return "", nil, err
	}
	name, err := syscall.Getsockname(s)
	if err != nil {
		free()
		return "", nil, err
	}
	got := name.(*syscall.SockaddrInet4)
	return (&net.TCPAddr{IP: got.Addr[:], Port: got.Port}).String(), free, nil
}
