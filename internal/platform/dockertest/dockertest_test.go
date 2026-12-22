package dockertest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGatewayAddr: the fakes listen on the private IPv4 gateway of the
// docker network bridge; any other answer of docker is an error, never an
// address open to other hosts.
func TestGatewayAddr(t *testing.T) {
	for _, out := range []string{"172.17.0.1\n", "fd00::1\n172.17.0.1\n\n"} {
		addr, err := gatewayAddr(out)
		require.NoError(t, err, "%q", out)
		assert.Equal(t, "172.17.0.1", addr, "%q", out)
	}
	for _, out := range []string{"", "\n", "<no value>\n", "0.0.0.0\n", "203.0.113.1\n", "fd00::1\n", "172.17.0.1/16\n"} {
		addr, err := gatewayAddr(out)
		assert.ErrorContains(t, err, "no private IPv4 gateway", "%q", out)
		assert.Empty(t, addr, "%q", out)
	}
}
