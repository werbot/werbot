//go:build linux

package connectcli

import (
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Linux only (SO_PEERCRED, /proc/net/tcp): the peer of a unix and of a
// loopback TCP connection from this process is this process's uid, and Listen
// passes them.
func TestPeerUIDLinux(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "run") // t.TempDir itself is 0755: Listen refuses it
	require.NoError(t, os.Mkdir(dir, 0o700))
	path := filepath.Join(dir, "s.sock")
	for _, spec := range []ListenSpec{{Network: "unix", Addr: path}, {Network: "tcp", Addr: "127.0.0.1:0"}} {
		raw, err := net.Listen(spec.Network, spec.Addr)
		require.NoError(t, err)
		c, err := net.Dial(spec.Network, raw.Addr().String())
		require.NoError(t, err)
		srv, err := raw.Accept()
		require.NoError(t, err)
		uid, err := peerUID(srv)
		require.NoError(t, err, spec.Network)
		assert.Equal(t, os.Getuid(), uid, spec.Network)
		_, _, _ = c.Close(), srv.Close(), raw.Close()

		e := startEcho(t, spec)
		echoPing(t, e.dial(t), "ping")
		assert.Empty(t, e.reasons(), spec.Network)
	}
}

func TestProcAddr(t *testing.T) {
	ap := netip.MustParseAddrPort("127.0.0.1:10443")
	assert.Equal(t, "0100007F:28CB", procAddr(ap, false))
	assert.Equal(t, "0000000000000000FFFF00000100007F:28CB", procAddr(ap, true))
	six := netip.MustParseAddrPort("[::1]:10443")
	assert.Equal(t, "00000000000000000000000001000000:28CB", procAddr(six, true))
	assert.Empty(t, procAddr(six, false), "an IPv6 address is not in /proc/net/tcp")
}

// The uid is the one of the line whose local and remote addresses are the
// client's; another socket of the same ports in reverse is not it.
func TestProcUID(t *testing.T) {
	table := "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode\n" +
		"   0: 0100007F:28CB 0100007F:D431 01 00000000:00000000 00:00000000 00000000  1000        0 11 1 0 20 4 30 10 -1\n" +
		"   1: 0100007F:D431 0100007F:28CB 01 00000000:00000000 00:00000000 00000000  4242        0 12 1 0 20 4 30 10 -1\n"
	uid, ok := procUID([]byte(table), "0100007F:D431", "0100007F:28CB")
	require.True(t, ok)
	assert.Equal(t, 4242, uid)
	_, ok = procUID([]byte(table), "0100007F:D432", "0100007F:28CB")
	assert.False(t, ok)
}

// A peer that is gone is not found: the connection is refused, not passed.
func TestPeerUIDGone(t *testing.T) {
	_, err := tcpPeerUID(netip.MustParseAddrPort("127.0.0.1:1"), netip.MustParseAddrPort("127.0.0.1:2"))
	assert.Error(t, err)
}
