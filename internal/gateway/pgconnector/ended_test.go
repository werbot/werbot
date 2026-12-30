package pgconnector

import (
	"context"
	"io"
	"net"
	"syscall"
	"testing"
	"testing/synctest"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// wire is the wire form of the messages m.
func wire[M interface{ Encode([]byte) ([]byte, error) }](t *testing.T, m ...M) (out []byte) {
	t.Helper()
	for _, x := range m {
		var err error
		out, err = x.Encode(out)
		require.NoError(t, err)
	}
	return out
}

// A client that is there gets the whole answer of a database that has closed, its last
// error too, however long it takes, also when it still sends. A message that the database
// did not take is an error of the session and no line of the querylog.
func TestPGTargetEnds(t *testing.T) {
	batch := []pgproto3.FrontendMessage{&pgproto3.Parse{Query: "select late"}, &pgproto3.Bind{}, &pgproto3.Execute{}, &pgproto3.Sync{}}
	query := []pgproto3.FrontendMessage{&pgproto3.Query{String: "select x"}}
	done := []pgproto3.BackendMessage{&pgproto3.DataRow{Values: [][]byte{connectortest.LongAnswer()}},
		&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")}, &pgproto3.ReadyForQuery{TxStatus: 'I'}}
	fatal := &pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "57P01", Message: "terminating connection"}
	for name, c := range map[string]struct {
		first, each []pgproto3.FrontendMessage
		answer      []pgproto3.BackendMessage
		log         []string
	}{
		"a query":         {query, query, append(done[:3:3], fatal), []string{"allow select x "}},
		"a batch":         {query, batch, append(done[:3:3], fatal), []string{"allow select x "}},
		"a Sync":          {query, batch[3:], append(done[:3:3], fatal), []string{"allow select x "}},
		"a batch it took": {append(query[:1:1], batch...), batch, append(done[:3:3], &pgproto3.ParseComplete{}, &pgproto3.BindComplete{}, fatal), []string{"allow select x ", "allow select late 57P01: terminating connection"}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, rec, answer := connectortest.NewSlowClient(), &connectortest.MemRecording{}, wire(t, c.answer...)
				start := &pgproto3.StartupMessage{ProtocolVersion: pgproto3.ProtocolVersion30, Parameters: map[string]string{"user": "nobody", "database": "main"}}
				first := wire(t, c.first...)
				client.First, client.Each = string(append(wire(t, start), first...)), string(wire(t, c.each...))
				err := Connector{}.Serve(t.Context(), &gateway.Session{ID: uuid.New(), Kind: gateway.KindStream, Stream: client, Recording: rec, Secret: passwordSecret(marker),
					Resource: testResource(t, &postgresv1.Config{Host: "10.0.0.5", Port: 5432, Database: "main", Username: "app", Sslmode: "disable"}),
					Dial: func(context.Context, string, string) (net.Conn, error) {
						return connectortest.NewEndedTarget(func(nc net.Conn) {
							b := pgproto3.NewBackend(nc, nc)
							if _, err := b.ReceiveStartupMessage(); err == nil && fakeLogin(b) {
								_, _ = io.ReadFull(nc, make([]byte, len(first)))
							}
						}, answer), nil
					}})
				require.ErrorIs(t, err, syscall.EPIPE)
				got := client.Got.Bytes()
				require.Greater(t, len(got), len(answer), "%d bytes of %d", len(got), len(answer))
				require.Equal(t, answer[len(answer)-200:], got[len(got)-200:])
				var log []string
				for _, e := range rec.Entries() {
					log = append(log, e.Decision+" "+e.Text+" "+e.Error)
				}
				require.Equal(t, c.log, log)
			})
		})
	}
}
