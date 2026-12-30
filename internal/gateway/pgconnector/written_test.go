package pgconnector

import (
	"bytes"
	"context"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// cutMark is in the write in which the connection to the database breaks.
const cutMark = "werbot:cut"

// dialsBy makes dial the dialer of the session.
func dialsBy(dial func(context.Context, string, string) (net.Conn, error)) func(*proxy) {
	return func(p *proxy) {
		p.prepare = func(_ context.Context, s *gateway.Session) error { s.Dial = dial; return nil }
	}
}

// wholeOf counts the whole Execute and Flush messages of b.
func wholeOf(b []byte) (executes, flushes int) {
	from := pgproto3.NewBackend(bytes.NewReader(b), nil)
	for {
		msg, err := from.Receive()
		if err != nil {
			return executes, flushes
		}
		switch msg.(type) {
		case *pgproto3.Execute:
			executes++
		case *pgproto3.Flush:
			flushes++
		}
	}
}

// executed is a Bind of statement s with param and its Execute.
func executed(param string) []pgproto3.FrontendMessage {
	return []pgproto3.FrontendMessage{&pgproto3.Bind{PreparedStatement: "s", Parameters: [][]byte{[]byte(param)}}, &pgproto3.Execute{}}
}

// Of a batch that goes on after a pause, exactly the statements that the connection took
// to their last byte have a line, wherever it breaks: the Flush messages that the gateway
// adds, before the pause and after it, also right before an Execute, shift no bound. An Execute has its line also
// without its Sync.
func TestLinesOfTheWrittenStatements(t *testing.T) {
	text := valuesText(0) // a line of it is long, its Bind and Execute are not
	fits := maxWaiting / (&item{log: true, entry: dbproxy.Entry{Text: text, Statement: "s", DB: "main"}}).lineSize()
	const more, rest = 8, 5
	last := executed(cutMark)
	for range rest - 1 {
		last = append(last, &pgproto3.Execute{})
	}
	last = append(last, &pgproto3.Sync{})
	seen := map[int]bool{}
	for short := 0; short < len(wire(t, last...))+3*len(flushMessage); short += 3 { // less than a Flush, and it meets the last bytes
		conn := &connectortest.CutConn{Mark: cutMark, Short: short}
		p := fakeProxy(t.Context(), t, func(b *pgproto3.Backend) {
			b.Send(&pgproto3.ParseComplete{})
			got := 0
			fakeLoop(b, func(msg pgproto3.FrontendMessage) {
				if _, ok := msg.(*pgproto3.Execute); !ok {
					return
				}
				got++
				b.Send(&pgproto3.BindComplete{})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
				if got >= fits { // the client side waits for room until the first replies
					_ = b.Flush()
				}
			})
		}, dialsBy(conn.Dial))
		_, f := rawClient(t, p)
		f.Send(&pgproto3.Parse{Name: "s", Query: text})
		for range fits + more {
			send(t, f, executed("")...)
		}
		for n := 0; n < fits+more; {
			msg, err := f.Receive()
			require.NoError(t, err)
			if _, ok := msg.(*pgproto3.CommandComplete); ok {
				n++
			}
		}
		send(t, f, last...)
		_ = p.serveErr(t)
		es := p.rec.Entries()
		whole, flushes := wholeOf(conn.Took)
		require.Len(t, es, fits+more+whole, "%d bytes short", short)
		for i, e := range es {
			require.Equal(t, i >= fits+more, e.Error == noReply, "line %d, %d bytes short", i, short)
		}
		seen[whole] = true
		if short == 0 {
			require.Greater(t, flushes, 1)
		}
	}
	require.Len(t, seen, rest+1)
}

// The same for a simple query.
func TestLineOfAWrittenQuery(t *testing.T) {
	const query = "select '" + cutMark + "'"
	for short, want := range map[int][]said{0: {{"query", "allow", query, "", noReply}}, 1: nil} {
		p := silentProxy(t, nil, dialsBy((&connectortest.CutConn{Mark: cutMark, Short: short}).Dial))
		_, f := rawClient(t, p)
		send(t, f, &pgproto3.Query{String: query})
		_ = p.serveErr(t)
		require.Equal(t, want, allSaid(p.rec.Entries()), "%d bytes short", short)
	}
}

// The same for an approved write, which has a connection of its own.
func TestLineOfAWrittenWrite(t *testing.T) {
	warm(t)
	const write = "UPDATE t SET a = 2 WHERE b = '" + cutMark + "'"
	query := []pgproto3.FrontendMessage{&pgproto3.Query{String: write}}
	batch := []pgproto3.FrontendMessage{&pgproto3.Parse{Query: write}, &pgproto3.Bind{}, &pgproto3.Execute{}, &pgproto3.Sync{}}
	for name, tc := range map[string]struct {
		msgs  []pgproto3.FrontendMessage
		short int
		want  []said
	}{
		"query":                    {query, 0, []said{{"query", "allow", write, "", noReply}}},
		"query, a byte short":      {query, 1, nil},
		"batch without its Sync":   {batch, len(wire(t, batch[3:]...)), []said{{"execute", "allow", write, "", noReply}}},
		"batch, its Execute short": {batch, len(wire(t, batch[3:]...)) + 1, nil},
	} {
		t.Run(name, func(t *testing.T) {
			h, rec := newHooks(agentLimits())
			rec.cred = passwordSecret(marker)
			p := silentProxy(t, nil, withHooks(h), dialsBy(func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&connectortest.CutConn{Mark: cutMark, Short: tc.short}).Dial(ctx, network, address)
			}))
			_, f := rawClient(t, p)
			send(t, f, tc.msgs...)
			_ = p.serveErr(t)
			require.Equal(t, tc.want, allSaid(p.rec.Entries()))
		})
	}
}

// A query that waits in the gateway for the rest of the next message never reached the
// database when the client leaves.
func TestNoLineOfAHeldQuery(t *testing.T) {
	p := silentProxy(t, func(_ *pgproto3.Backend, msg pgproto3.FrontendMessage) { t.Errorf("the database got %T", msg) })
	conn, _ := rawClient(t, p)
	_, err := conn.Write(append(wire(t, &pgproto3.Query{String: "select 1"}), 'Q', 0, 0, 0, 99, 's'))
	require.NoError(t, err)
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, conn.Close())
	_ = p.serveErr(t)
	require.Empty(t, p.rec.Entries())
}

// A query that the database answers only with the end of the connection has one line, with
// the error that the database told.
func TestLineOfAQueryAnsweredByTheEnd(t *testing.T) {
	const text = "terminating connection due to administrator command"
	p := fakeProxy(t.Context(), t, func(b *pgproto3.Backend) {
		if _, err := b.Receive(); err == nil {
			b.Send(&pgproto3.ErrorResponse{Severity: "FATAL", SeverityUnlocalized: "FATAL", Code: "57P01", Message: text})
			_ = b.Flush()
		}
	})
	_, f := rawClient(t, p)
	send(t, f, &pgproto3.Query{String: "select 1"})
	require.Equal(t, "57P01", fatalOf(t, f).Code)
	_ = p.serveErr(t)
	require.Equal(t, []said{{"query", "allow", "select 1", "", "57P01: " + text}}, allSaid(p.rec.Entries()))
}
