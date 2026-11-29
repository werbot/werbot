//go:build unix

package esconnector

import (
	"net"
	"syscall"
)

// peerClosed reports whether the database closed the idle connection nc
// or sent on it unasked: one non-blocking peek at its socket, so no request
// goes out on a connection that cannot answer it. A connection without a
// socket is taken as open. The probe is best effort: it misses a TLS
// record tls.Conn already read and bytes that arrive after the peek.
func peerClosed(nc net.Conn) bool {
	if tc, ok := nc.(interface{ NetConn() net.Conn }); ok { // TLS: the socket under it
		nc = tc.NetConn()
	}
	sc, ok := nc.(syscall.Conn)
	if !ok {
		return false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return true
	}
	var b [1]byte
	var n int
	var perr error
	if err := rc.Read(func(fd uintptr) bool {
		n, _, perr = syscall.Recvfrom(int(fd), b[:], syscall.MSG_PEEK)
		return true // the socket is non-blocking: never wait
	}); err != nil {
		return true
	}
	return n > 0 || perr != syscall.EAGAIN //nolint:errorlint // a raw errno
}
