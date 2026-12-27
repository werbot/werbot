package connectcli

import (
	"math/rand/v2"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

const testPorts = 12000

var (
	testPortsFrom = rand.Uint32N(testPorts) //nolint:gosec // a port, not a secret; two processes start apart
	testPortsUsed atomic.Uint32
)

// freePortNum is a TCP and UDP port free on 127.0.0.1 right now. It is below the
// ports the system hands out itself (32768 and up on Linux, 49152 on macOS): no
// connection and no listener on port 0 takes it before Run listens there. No
// other call in this process gives it.
func freePortNum(t *testing.T) uint16 {
	t.Helper()
	for n := testPortsUsed.Add(1); n <= testPorts; n = testPortsUsed.Add(1) {
		port := uint16(20000 + (testPortsFrom+n)%testPorts)
		ln, _, err := listen(t.Context(), false, port, ListenSpec{}, "")
		if err != nil {
			continue
		}
		_ = ln.Close()
		if _, pc, err := listen(t.Context(), true, port, ListenSpec{}, ""); err == nil {
			_ = pc.Close()
			return port
		}
	}
	t.Fatal("no free port")
	return 0
}

// Two resources of one test never get the same port, also before Run listens.
func TestFreePortNumOnce(t *testing.T) {
	seen := map[uint16]bool{}
	for range 40 {
		port := freePortNum(t)
		require.False(t, seen[port], port)
		require.Less(t, port, uint16(32768), "the system hands it out")
		seen[port] = true
	}
}
