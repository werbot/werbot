package mysqlconnector

import (
	"context"
	"errors"
	"net"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mysqlv1 "github.com/werbot/werbot/gen/werbot/connector/mysql/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// staleValue is the session's outdated password in the refetch tests.
const staleValue = "werbot-stale-pw-52"

// refreshTo are hooks whose RefreshCredential answers the password v; calls counts it.
func refreshTo(v string, calls *atomic.Int32) gateway.SessionHooks {
	return gateway.SessionHooks{RefreshCredential: func(context.Context) (gateway.Secret, error) {
		calls.Add(1)
		return passwordSecret(v), nil
	}}
}

// A database refusing the session password gets one more login on a new
// connection with the refetched value; the same value is not tried again
// and the client gets the database's own 1045.
func TestMySQLRefetchOnAuthFailure(t *testing.T) {
	d := mysqlStand(t)
	var calls atomic.Int32
	g := listenGW(t, d.config(t, "werbot"), passwordSecret(staleValue), refreshTo(standPassword, &calls))
	c, err := g.connect(t)
	require.NoError(t, err)
	assert.Equal(t, "1", value(t, c, "SELECT 1"))
	assert.EqualValues(t, 1, calls.Load())

	calls.Store(0)
	g = listenGW(t, d.config(t, "werbot"), passwordSecret(staleValue), refreshTo(staleValue, &calls))
	_, err = g.connect(t)
	assert.Equal(t, uint16(mysql.ER_ACCESS_DENIED_ERROR), unwrapMy(t, err).Code)
	require.ErrorIs(t, g.serveErr(t), gateway.ErrTargetAuth)
	assert.EqualValues(t, 1, calls.Load())
}

// The fake database's retry: the refetched value logs in on a second connection.
func TestMySQLRefetchFake(t *testing.T) {
	db := startDB(t, mysqltest.Options{})
	var calls atomic.Int32
	g := listenGW(t, configOf(t, db), passwordSecret(staleValue), refreshTo(marker, &calls))
	c, err := g.connect(t)
	require.NoError(t, err)
	_, err = c.Execute("SELECT 1")
	require.NoError(t, err)
	assert.EqualValues(t, 1, calls.Load())
	logins := db.Logins()
	require.Len(t, logins, 2, "the retry is a new connection")
	assert.False(t, logins[0].OK)
	assert.True(t, logins[1].OK)
}

// closedConfig is a config of a port nothing listens on.
func closedConfig(t *testing.T) *mysqlv1.Config {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	require.NoError(t, ln.Close())
	p, _ := strconv.Atoi(port)
	return &mysqlv1.Config{Host: "127.0.0.1", Port: uint32(p), TlsMode: "disable", Username: "app"} //nolint:gosec // a listener port
}

// Only the database's refusal of the credential is ErrTargetAuth and asks
// for a refetch; another database error or a network refusal is not.
func TestDBConnectorsMapTargetAuth(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cfg    func(t *testing.T) *mysqlv1.Config
		secret string
		auth   bool
	}{
		{name: "access denied", secret: staleValue, auth: true, cfg: func(t *testing.T) *mysqlv1.Config {
			return configOf(t, startDB(t, mysqltest.Options{}))
		}},
		{name: "unknown database", secret: marker, cfg: func(t *testing.T) *mysqlv1.Config {
			return configOf(t, startDB(t, mysqltest.Options{LoginError: &mysql.MyError{Code: mysql.ER_BAD_DB_ERROR, State: "42000", Message: "Unknown database"}}))
		}},
		{name: "network refusal", secret: marker, cfg: closedConfig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			g := listenGW(t, tc.cfg(t), passwordSecret(tc.secret), refreshTo(tc.secret, &calls))
			_, err := g.connect(t)
			require.Error(t, err)
			if tc.auth {
				assert.Equal(t, uint16(mysql.ER_ACCESS_DENIED_ERROR), unwrapMy(t, err).Code, "the client gets the database's code")
			}
			serr := g.serveErr(t)
			require.Error(t, serr)
			assert.Equal(t, tc.auth, errors.Is(serr, gateway.ErrTargetAuth), serr)
			assert.Equal(t, tc.auth, calls.Load() == 1, "a refetch only for the target's refusal")
		})
	}
}
