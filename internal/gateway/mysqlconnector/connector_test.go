package mysqlconnector

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

func TestConnectorRegistered(t *testing.T) {
	c, ok := gateway.LookupConnector("mysql")
	require.True(t, ok)
	require.Equal(t, "mysql", c.Type())
	require.Equal(t, []gateway.Kind{gateway.KindStream}, c.Kinds())
	require.EqualError(t, c.Serve(t.Context(), &gateway.Session{}), "mysql: remote forwards are not supported")
}

func TestDialsTarget(t *testing.T) {
	_, ok := any(Connector{}).(gateway.TargetDialer)
	require.True(t, ok, "the database is dialled through Session.Dial (Ruling C22)")
}

func TestDatabaseNotInSessionStart(t *testing.T) {
	_, ok := any(Connector{}).(gateway.PreSession)
	require.False(t, ok, "no PreSession: session.start has no db_name (Ruling C19)")
}

// mute is a database connection that drops the gateway's lexing read: the
// database never answers it.
type mute struct{ net.Conn }

func (m mute) Write(p []byte) (int, error) {
	if bytes.Contains(p, []byte(lexingQuery)) {
		return len(p), nil
	}
	return m.Conn.Write(p)
}

func TestSetupBounded(t *testing.T) {
	db := startDB(t, mysqltest.Options{})
	s := testSession()
	s.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		nc, err := tcpDial(ctx, network, addr)
		return mute{nc}, err
	}
	c := &session{s: s, cfg: configOf(t, db), stmts: map[uint32]*stmt{}}
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.login(ctx, 0, serverCollation, "") }()
	select {
	case err := <-done:
		require.Error(t, err, "a database that never answers the setup fails the login")
	case <-time.After(5 * time.Second):
		t.Fatal("the setup before the client's OK has no deadline")
	}
	require.Equal(t, 1, db.Conns())
}
