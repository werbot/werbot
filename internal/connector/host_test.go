package connector

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	connectorv1 "github.com/werbot/werbot/gen/werbot/connector/v1"
)

func TestValidHost(t *testing.T) {
	assert.True(t, ValidHost("10.0.0.5"))
	assert.True(t, ValidHost(strings.Repeat("a", 253)))
	assert.True(t, ValidHost("::1"))
	assert.True(t, ValidHost("fe80::1"))
	for _, h := range []string{"", "a b", "a/b", strings.Repeat("a", 254), "[::1]", "h:80", "[::1]:22", "fe80::1%eth0", "h\r\n", "h\x00", "a\tb"} {
		assert.False(t, ValidHost(h), h)
	}
}

func TestCheckPorts(t *testing.T) {
	rs, err := CheckPorts([]*connectorv1.PortRange{{Port: 80}, {Port: 8000, EndPort: 8010}})
	require.NoError(t, err)
	assert.Equal(t, []PortRange{{Port: 80}, {Port: 8000, EndPort: 8010}}, rs)

	_, err = CheckPorts(nil)
	assert.Error(t, err)
	_, err = CheckPorts([]*connectorv1.PortRange{{Port: 70000}})
	assert.Error(t, err)
	_, err = CheckPorts([]*connectorv1.PortRange{{Port: 80}, {Port: 80}})
	assert.Error(t, err)
}

func TestValidLogin(t *testing.T) {
	assert.True(t, ValidLogin("", MaxLogin))
	assert.True(t, ValidLogin("admin", MaxLogin))
	for _, l := range []string{"a b", strings.Repeat("a", 65), "admin\r\n", "a\x00", "a\tb"} {
		assert.False(t, ValidLogin(l, MaxLogin), l)
	}
	assert.True(t, ValidLogin(strings.Repeat("a", 80), 80))
	assert.False(t, ValidLogin(strings.Repeat("a", 81), 80))
}

// TestValidTarget: the host and port of a database config; port 0 takes the
// default and HostPortEndpoint serves it.
func TestValidTarget(t *testing.T) {
	port := uint32(0)
	require.NoError(t, ValidTarget("db", "db.internal", &port, 5432))
	assert.Equal(t, uint32(5432), port)
	port = 65536
	require.EqualError(t, ValidTarget("db", "db.internal", &port, 5432), "db: invalid port")
	port = 1
	require.EqualError(t, ValidTarget("db", "a b", &port, 5432), "db: invalid host")
	assert.Equal(t, Endpoint{Host: "h", Ports: []PortRange{{Port: 5432}}}, HostPortEndpoint("h", 0, 5432))
	assert.Equal(t, Endpoint{Host: "h", Ports: []PortRange{{Port: 6000}}}, HostPortEndpoint("h", 6000, 5432))
}

func TestValidLabel(t *testing.T) {
	for _, s := range []string{"a", "prod-1", "0", strings.Repeat("a", 63)} {
		assert.True(t, ValidLabel(s), s)
	}
	for _, s := range []string{"", "-a", "a-", "a.b", "A", "a_b", "a\n", strings.Repeat("a", 64)} {
		assert.False(t, ValidLabel(s), s)
	}
}
