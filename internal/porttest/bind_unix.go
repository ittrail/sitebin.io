//go:build unix

package porttest

import (
	"net"
	"net/netip"
	"syscall"
)

// bind binds a socket to addr, an IPv4 address with its port, and answers
// the address it got and what closes the socket.
func bind(addr string) (string, func(), error) {
	at, err := netip.ParseAddrPort(addr)
	if err != nil {
		return "", nil, err
	}
	syscall.ForkLock.RLock()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return "", nil, err
	}
	free := func() { syscall.Close(fd) }
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: at.Addr().As4(), Port: int(at.Port())}); err != nil {
		free()
		return "", nil, err
	}
	// From here on Linux lets a socket that has the option too, as each of
	// Go's listeners does, bind the same port by its number. A socket that
	// asks for any port is still never given this one.
	if err := syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1); err != nil {
		free()
		return "", nil, err
	}
	name, err := syscall.Getsockname(fd)
	if err != nil {
		free()
		return "", nil, err
	}
	got := name.(*syscall.SockaddrInet4)
	return (&net.TCPAddr{IP: got.Addr[:], Port: got.Port}).String(), free, nil
}
