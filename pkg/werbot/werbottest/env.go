package werbottest

import (
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net"
	"testing"

	"github.com/stretchr/testify/require"
)

// serverConns is the size of the pool of a server, the smallest that docs/scaling.md
// recommends. By default it grows with the CPUs, and with it how many calls that wait
// run at once.
const serverConns = "10"

// serverEnv is the environment of one in-process server on the database at
// dbURL (with parameters): free 127.0.0.1 ports, a fresh data directory and secret key, and
// development mode (session cookies without Secure over plain http).
func serverEnv(t testing.TB, dbURL string) map[string]string {
	t.Helper()
	httpAddr, internal := freeAddr(t), freeAddr(t)
	key := make([]byte, 32)
	_, _ = rand.Read(key) // never fails
	return map[string]string{
		"WERBOT_DATABASE_URL": dbURL + "&pool_max_conns=" + serverConns, "WERBOT_HTTP_ADDR": httpAddr, "WERBOT_PUBLIC_URL": "http://" + httpAddr,
		"WERBOT_SECRET_KEY": base64.StdEncoding.EncodeToString(key), "WERBOT_GATEWAY_ADDR": freeAddr(t),
		"WERBOT_INTERNAL_ADDR": internal, "WERBOT_INTERNAL_URL": "https://" + internal,
		"WERBOT_DATA_DIR": t.TempDir(), "WERBOT_ENV": "development", "WERBOT_GATEWAY_SSH_ADDR": freeAddr(t),
	}
}

// addEnv adds env to vars; a variable vars has already is an error.
func addEnv(vars, env map[string]string) error {
	for name, value := range env {
		if _, own := vars[name]; own {
			return fmt.Errorf("werbottest: Options.Env must not set %s: Start sets it", name)
		}
		vars[name] = value
	}
	return nil
}

// freeAddr is a 127.0.0.1 address with a port free a moment ago.
func freeAddr(t testing.TB) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return addr
}
