package app

import (
	"fmt"
	"math/rand/v2"
	"net"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

const testPorts = 12000

var (
	testPortsFrom = rand.Int32N(testPorts) //nolint:gosec // a port, not a secret; two processes start apart
	testPortsUsed atomic.Int32
)

// freeAddr is a loopback address for a server a test starts later. Its port is
// below the ports the system hands out itself (32768 and up on Linux, 49152 on
// macOS): no connection and no listener on port 0 takes it in between. No other
// call in this process gives it.
func freeAddr(t *testing.T) string {
	t.Helper()
	for n := testPortsUsed.Add(1); n <= testPorts; n = testPortsUsed.Add(1) {
		addr := fmt.Sprintf("127.0.0.1:%d", 20000+(testPortsFrom+n)%testPorts)
		if c, err := net.Dial("tcp", addr); err == nil { // macOS lets a listener on 127.0.0.1 hide one on all addresses
			_ = c.Close()
			continue
		}
		if l, err := net.Listen("tcp", addr); err == nil {
			require.NoError(t, l.Close())
			return addr
		}
	}
	t.Fatal("no free port")
	return ""
}

// Two servers of one test never get the same address, also before the first
// one listens.
func TestFreeAddrOnce(t *testing.T) {
	seen := map[string]bool{}
	for range 400 {
		addr := freeAddr(t)
		require.False(t, seen[addr], addr)
		seen[addr] = true
	}
}
