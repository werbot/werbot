package mysqlconnector

import (
	"bufio"
	"context"
	"net"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// The health prober finds both checks by type assertion.
var (
	_ gateway.Prober          = Connector{}
	_ gateway.ReadonlyChecker = Connector{}
)

func probe(t *testing.T, cfg *mysqlv1.Config, dial func(context.Context, string, string) (net.Conn, error)) error {
	return Connector{}.Probe(t.Context(), gateway.Resource{Name: "mysql-test", Config: marshal(t, cfg)}, dial)
}

func TestProbeCompletesHandshake(t *testing.T) {
	db := startDB(t, mysqltest.Options{}) // account app/marker
	require.NoError(t, probe(t, configOf(t, db), tcpDial), "access denied means alive")
	logins := db.Logins()
	require.Len(t, logins, 1, "one full handshake")
	require.Equal(t, probeUser, logins[0].User, "never the resource user")
	require.True(t, logins[0].EmptyAuth, "no credential")
	require.False(t, logins[0].OK)
	require.Zero(t, logins[0].Caps&mysql.CLIENT_LOCAL_FILES)
	require.Empty(t, db.Queries())

	open := mysqltest.Start(t, mysqltest.Options{User: probeUser}) // a probe account without a password
	require.NoError(t, probe(t, configOf(t, open), tcpDial))
	require.True(t, open.Logins()[0].OK)
}

// errGreeting is a server that answers every connection with an ERR packet
// of code instead of its greeting, as a blocked host or a full server does.
func errGreeting(t *testing.T, code uint16) *mysqlv1.Config {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			w := bufio.NewWriter(c)
			if writePacket(w, 0, errPacket(code, "HY000", "refused")) == nil {
				_ = w.Flush()
			}
			_ = c.Close()
		}
	}()
	return configOf(t, &mysqltest.DB{Addr: ln.Addr().String()})
}

func TestProbeErrors(t *testing.T) {
	for _, code := range []uint16{mysql.ER_HOST_IS_BLOCKED, mysql.ER_CON_COUNT_ERROR} {
		require.Error(t, probe(t, errGreeting(t, code), tcpDial), code)
	}
	for _, code := range aliveCodes {
		require.NoError(t, probe(t, errGreeting(t, code), tcpDial), code)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closed := configOf(t, &mysqltest.DB{Addr: ln.Addr().String()})
	require.NoError(t, ln.Close())
	require.Error(t, probe(t, closed, tcpDial))

	panicky := func(context.Context, string, string) (net.Conn, error) { panic("malformed") }
	require.ErrorIs(t, probe(t, closed, panicky), errLoginPanic)
}

func TestProbeUsesDialAndTLS(t *testing.T) {
	db, ca := tlsDB(t)
	var nets, addrs []string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		nets, addrs = append(nets, network), append(addrs, addr)
		return tcpDial(ctx, network, addr)
	}
	cfg := configOf(t, db)
	cfg.TlsMode, cfg.CaPem = "verify-ca", ca
	require.NoError(t, probe(t, cfg, dial))
	require.Equal(t, []string{"tcp"}, nets)
	require.Equal(t, []string{db.Addr}, addrs)
	require.NotZero(t, db.Logins()[0].Caps&mysql.CLIENT_SSL, "TLS per tls_mode")

	cfg.TlsMode, cfg.CaPem = "verify-full", "" // the system roots do not know the server
	require.Error(t, probe(t, cfg, dial))

	plain := startDB(t, mysqltest.Options{})
	cfg = configOf(t, plain)
	cfg.TlsMode = "verify-full"
	require.Error(t, probe(t, cfg, dial), "a database without TLS fails verify-full")
	for _, l := range plain.Logins() { // go-mysql's server may record the aborted handshake, without a user
		require.Empty(t, l.User, "no handshake response without TLS")
	}
}
