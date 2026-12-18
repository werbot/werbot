package gateway

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestConfigHTTPSAddr: the https front address comes from its variable or
// --https-addr (the flag wins) and is off by default.
func TestConfigHTTPSAddr(t *testing.T) {
	c, err := LoadConfig(nil, env(nil))
	require.NoError(t, err)
	require.Empty(t, c.HTTPSAddr)
	c, err = LoadConfig(nil, env(map[string]string{envHTTPSAddr: ":8443"}))
	require.NoError(t, err)
	require.Equal(t, ":8443", c.HTTPSAddr)
	c, err = LoadConfig([]string{"--https-addr", "127.0.0.1:9443"}, env(map[string]string{envHTTPSAddr: ":8443"}))
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1:9443", c.HTTPSAddr)
	require.Contains(t, ConfigVars(), envHTTPSAddr)
}

// TestHTTPSFrontDisabled: without an address the https front opens no
// listener and serves nothing; with one it listens there.
func TestHTTPSFrontDisabled(t *testing.T) {
	ln, err := listenHTTPS(Config{})
	require.NoError(t, err)
	require.Nil(t, ln)
	require.NoError(t, <-serveHTTPS(t.Context(), nil, nil, nil, nil), "an off front returns at once")

	ln, err = listenHTTPS(Config{HTTPSAddr: "127.0.0.1:0"})
	require.NoError(t, err, "positive control: an address opens the listener")
	require.NotNil(t, ln)
	require.NoError(t, ln.Close())
	_, err = listenHTTPS(Config{HTTPSAddr: "127.0.0.1:-1"})
	require.Error(t, err)
}
