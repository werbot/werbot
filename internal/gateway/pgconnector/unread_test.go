package pgconnector

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

// unread is the stream of a client: once stopped, nothing sent to the client,
// its close included, returns before the test ends. Its input goes on.
type unread struct {
	io.ReadWriteCloser
	stopped atomic.Bool
	free    chan struct{}
}

func (u *unread) wait() {
	if u.stopped.Load() {
		<-u.free
	}
}

func (u *unread) Write(b []byte) (int, error) { u.wait(); return u.ReadWriteCloser.Write(b) }
func (u *unread) Close() error                { u.wait(); return u.ReadWriteCloser.Close() }

// tooLargeToMask is a proxy with a mask before a database that answers "big"
// with a row over the limit of a masked one and nothing else; got gets the
// queries, gone is closed with the database connection.
func tooLargeToMask(t *testing.T, opts ...func(*proxy)) (p *proxy, got chan string, gone chan struct{}) {
	t.Helper()
	got, gone = make(chan string, 16), make(chan struct{})
	h := gateway.SessionHooks{Mask: func(b []byte) []byte { return b }}
	p = fakeProxy(t.Context(), t, func(b *pgproto3.Backend) {
		defer close(gone)
		fakeLoop(b, func(msg pgproto3.FrontendMessage) {
			q, ok := msg.(*pgproto3.Query)
			if !ok {
				return
			}
			got <- q.String
			if q.String == "big" {
				b.Send(&pgproto3.DataRow{Values: [][]byte{bytes.Repeat([]byte("a"), maxParsed+1)}})
				_ = b.Flush()
			}
		})
	}, append(opts, withHooks(h))...)
	return p, got, gone
}

// The end of a session closes the database first: a client that reads nothing
// does not hold it, and what it sends then goes nowhere and has no line.
func TestEndClosesDatabaseFirst(t *testing.T) {
	c := &unread{free: make(chan struct{})}
	p, got, gone := tooLargeToMask(t, func(p *proxy) {
		p.prepare = func(_ context.Context, s *gateway.Session) error {
			c.ReadWriteCloser, s.Stream = s.Stream, c
			return nil
		}
	})
	_, f := rawClient(t, p)
	c.stopped.Store(true)
	send(t, f, &pgproto3.Query{String: "before"}, &pgproto3.Query{String: "big"})
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("the database connection is open")
	}
	send(t, f, &pgproto3.Query{String: "after"})
	time.Sleep(200 * time.Millisecond)
	close(c.free)
	require.ErrorIs(t, p.serveErr(t), errTooLarge)
	close(got)
	var reached []string
	for q := range got {
		reached = append(reached, q)
	}
	require.Equal(t, []string{"before", "big"}, reached)
	require.Equal(t, []said{{"query", "allow", "before", "", noReply}, {"query", "allow", "big", "", noReply}}, allSaid(p.rec.Entries()))
}

// What a client that reads gets today: the end of the connection, without a
// message and without a part of the row.
func TestTooLargeToMaskEndsClient(t *testing.T) {
	p, _, _ := tooLargeToMask(t)
	_, f := rawClient(t, p)
	send(t, f, &pgproto3.Query{String: "big"})
	_, err := f.Receive()
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.ErrorIs(t, p.serveErr(t), errTooLarge)
}
