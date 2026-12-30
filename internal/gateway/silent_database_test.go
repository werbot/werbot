package gateway_test

import (
	"context"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// pingedPostgres lets a client in with a notice right behind the login, so pgx sends its
// ping, and answers the queries from the ping on after the pauses, one for each. Without
// a pause left it answers no more.
func pingedPostgres(pauses ...time.Duration) func(net.Conn) {
	return func(c net.Conn) {
		b := pgproto3.NewBackend(c, c)
		if admitPostgres(b) != nil {
			return
		}
		b.Send(&pgproto3.NoticeResponse{Severity: "NOTICE", Code: "00000", Message: "hello"})
		for b.Flush() == nil {
			if _, err := b.Receive(); err != nil {
				return
			}
			if len(pauses) == 0 {
				_, _ = b.Receive() // until the gateway closes
				return
			}
			time.Sleep(pauses[0])
			pauses = pauses[1:]
			b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
			b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
		}
	}
}

// runPostgres runs a session on a database that serve serves; open counts the connections
// to it that the gateway has not closed.
func runPostgres(t *testing.T, serve func(net.Conn)) (g *gateway.EndGateway, f *front, open *atomic.Int32, done <-chan error) {
	t.Helper()
	open = &atomic.Int32{}
	g = gateway.NewEndGateway(t, true, func(context.Context, string, string) (net.Conn, error) {
		near, far := net.Pipe()
		open.Add(1)
		go func() { defer open.Add(-1); defer far.Close(); serve(far) }()
		return near, nil
	})
	f = newFront(t)
	done = g.Run(t.Context(), t, realConnectors["postgres"], func(s *gateway.Session) {
		f.as(s, gateway.KindStream)
		postgresSession(s, "10.0.0.5", 5432)
	})
	require.NoError(t, f.user.SetReadDeadline(time.Now().Add(time.Minute))) // the sweeper keeps the clock of the test going
	return g, f, open, done
}

// TestSilentDatabaseEndsSession: a database that lets the gateway in and then answers
// nothing ends the session after 10 seconds, like one that does not answer the login: the
// client reads why, the end is recorded and the place is free.
func TestSilentDatabaseEndsSession(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, f, open, done := runPostgres(t, pingedPostgres())
		begun := time.Now()
		start, err := postgresStart.Encode(nil)
		require.NoError(t, err)
		send(t, f, start)
		synctest.Wait()
		require.Equal(t, []int{1, 1}, []int{g.Places(), int(open.Load())}, "positive control")
		m, err := pgproto3.NewFrontend(f.user, f.user).Receive()
		require.NoError(t, err)
		e, ok := m.(*pgproto3.ErrorResponse)
		require.True(t, ok, "%T", m)
		assert.Equal(t, []string{"FATAL", "08006", "werbot: connection to pg failed"}, []string{e.Severity, e.Code, e.Message})
		require.ErrorIs(t, <-done, context.DeadlineExceeded)
		synctest.Wait()
		assert.Equal(t, 10*time.Second, time.Since(begun))
		assert.Equal(t, []string{"error"}, g.Ended())
		assert.Zero(t, g.Places())
		assert.Zero(t, open.Load(), "the connection to the database")
	})
}

// TestSlowQueryOutlivesLoginLimit: the limit of the login is none for the queries after it.
func TestSlowQueryOutlivesLoginLimit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g, f, _, done := runPostgres(t, pingedPostgres(9*time.Second, 30*time.Second))
		postgresLogin(t, f)
		query, err := (&pgproto3.Query{String: "select 1"}).Encode(nil)
		require.NoError(t, err)
		begun := time.Now()
		send(t, f, query)
		m, err := pgproto3.NewFrontend(f.user, f.user).Receive()
		require.NoError(t, err)
		assert.IsType(t, &pgproto3.CommandComplete{}, m)
		assert.Equal(t, 30*time.Second, time.Since(begun))
		assert.Empty(t, g.Ended())
		require.NoError(t, f.user.Close())
		<-done // it writes its end to the directory of the test
	})
}
