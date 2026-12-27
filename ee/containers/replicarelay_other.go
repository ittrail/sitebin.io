//go:build ee && !linux

package containers

import "net"

// What the kernel still holds for the replica is only known on Linux, where
// Sitebin runs. Elsewhere the replica's end has to do.

func unsentTo(*net.TCPConn) (int, error) { return 0, nil }
func pendingError(*net.TCPConn) error    { return nil }
