package connectcli

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"syscall"
)

// peerUID is the uid of the process at the other end of c: SO_PEERCRED of a
// unix socket, or the owner of the client's socket in /proc/net/tcp or tcp6.
var peerUID = func(c net.Conn) (int, error) {
	switch c := c.(type) {
	case *net.UnixConn:
		return unixPeerUID(c)
	case *net.TCPConn:
		return tcpPeerUID(c.RemoteAddr().(*net.TCPAddr).AddrPort(), c.LocalAddr().(*net.TCPAddr).AddrPort())
	}
	return 0, fmt.Errorf("peer uid: %T", c)
}

func unixPeerUID(c *net.UnixConn) (int, error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *syscall.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return int(cred.Uid), nil
}

// tcpPeerUID finds the socket of the client end of a loopback connection
// (local address client, remote address server) in /proc/net/tcp, then tcp6.
// A client that is gone is not found.
func tcpPeerUID(client, server netip.AddrPort) (int, error) {
	for i, name := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		table, err := os.ReadFile(name) //nolint:gosec // a fixed /proc path
		if err != nil {
			continue // no tcp6 without IPv6
		}
		six := i == 1
		if uid, ok := procUID(table, procAddr(client, six), procAddr(server, six)); ok {
			return uid, nil
		}
	}
	return 0, errors.New("peer uid: socket not found")
}

// procAddr is ap as /proc/net/tcp (or tcp6) prints it: each 32-bit word of
// the address in host byte order, then the port, in hex; "" for an IPv6
// address in tcp.
func procAddr(ap netip.AddrPort, six bool) string {
	var b []byte
	switch ip := ap.Addr(); {
	case six:
		a := ip.As16()
		b = a[:]
	case ip.Unmap().Is4():
		a := ip.Unmap().As4()
		b = a[:]
	default:
		return ""
	}
	var s strings.Builder
	for i := 0; i < len(b); i += 4 {
		_, _ = fmt.Fprintf(&s, "%08X", binary.NativeEndian.Uint32(b[i:]))
	}
	_, _ = fmt.Fprintf(&s, ":%04X", ap.Port())
	return s.String()
}

// procUID is the uid column of the line of table with local and remote addresses.
func procUID(table []byte, local, remote string) (int, bool) {
	for line := range strings.Lines(string(table)) {
		f := strings.Fields(line)
		if len(f) > 7 && f[1] == local && f[2] == remote {
			uid, err := strconv.Atoi(f[7])
			return uid, err == nil
		}
	}
	return 0, false
}
