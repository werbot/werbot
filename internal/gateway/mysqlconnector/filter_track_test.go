package mysqlconnector

import (
	"bufio"
	"context"
	"net"
	"testing"

	"github.com/go-mysql-org/go-mysql/client"
	"github.com/go-mysql-org/go-mysql/mysql"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/mysqlconnector/mysqltest"
)

// greetingCaps are the capability flags of the gateway's greeting to a
// client of a session of hooks h.
func greetingCaps(t *testing.T, h gateway.SessionHooks) uint32 {
	t.Helper()
	srvEnd, cliEnd := net.Pipe()
	t.Cleanup(func() { _ = srvEnd.Close(); _ = cliEnd.Close() })
	s := testSession()
	s.Stream = srvEnd
	ctx, cancel := context.WithCancel(gateway.WithHooks(t.Context(), h))
	done := make(chan struct{})
	go func() { defer close(done); _, _ = accept(ctx, s, "", allow, noConnect) }()
	t.Cleanup(func() { cancel(); <-done })
	_, p, err := readPacket(bufio.NewReader(cliEnd), nil)
	require.NoError(t, err)
	_, caps, _ := greeting(t, pkt(0, p))
	return caps
}

// A filtered session neither advertises CLIENT_SESSION_TRACK nor mirrors
// it to the database, even for a client that asks for it: the session
// state of OK packets is not filtered (Ruling T4-pre). An unfiltered one
// keeps both.
func TestFilteredSessionUntracked(t *testing.T) {
	asks := []client.Option{func(c *client.Conn) error { return c.SetCapability(mysql.CLIENT_SESSION_TRACK) }}
	require.NotZero(t, greetingCaps(t, gateway.SessionHooks{})&mysql.CLIENT_SESSION_TRACK, "positive control: advertised")
	g := serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1, RowWidth: 3}, opts: asks})
	require.NotZero(t, g.db.Logins()[0].Caps&mysql.CLIENT_SESSION_TRACK, "positive control: mirrored")

	h := filtered(&panFilter{})
	require.Zero(t, greetingCaps(t, h)&mysql.CLIENT_SESSION_TRACK, "a filtered greeting")
	require.NotZero(t, greetingCaps(t, h)&mysql.CLIENT_MULTI_STATEMENTS, "the rest of the greeting stays")
	g = serveGW(t, gwOpts{db: mysqltest.Options{Rows: 1, RowWidth: 3}, opts: asks, hooks: h})
	require.Zero(t, g.db.Logins()[0].Caps&mysql.CLIENT_SESSION_TRACK, "a filtered login")
	r, err := g.cli.Execute("SELECT c FROM t")
	require.NoError(t, err, "the client that asked still works")
	require.Equal(t, 1, r.RowNumber())
}
