package pgconnector

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
)

const farewell = "Session closed: the operator said so"

// farewellProxy is a session on a fake database; tell says farewell to its client and
// then ends it, as the gateway does.
func farewellProxy(t *testing.T, handle func(b *pgproto3.Backend)) (conn net.Conn, f *pgproto3.Frontend, tell func() (told <-chan struct{}), end func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	sessions := make(chan *gateway.Session, 1)
	p := fakeProxy(ctx, t, handle, func(p *proxy) {
		p.prepare = func(_ context.Context, s *gateway.Session) error { sessions <- s; return nil }
	})
	conn, f = rawClient(t, p)
	s := <-sessions
	return conn, f, func() <-chan struct{} {
		told := make(chan struct{})
		go func() { defer close(told); s.Farewell(farewell) }()
		return told
	}, cancel
}

// A client that waits for nothing reads the FATAL with its next message; then the
// connection is closed.
func TestPostgresFarewell(t *testing.T) {
	_, f, tell, end := farewellProxy(t, answerQueries)
	send(t, f, &pgproto3.Query{String: "select 1"})
	untilReady(t, f)
	<-tell()
	end()
	e := fatalOf(t, f)
	assert.Equal(t, []string{"FATAL", "FATAL", "57P01", "werbot: " + farewell}, []string{e.Severity, e.SeverityUnlocalized, e.Code, e.Message})
	_, err := f.Receive()
	require.Error(t, err)
}

// A session that does not relay, not yet or not any more, has nobody to tell and does not
// wait.
func TestPostgresFarewellWithoutRelay(t *testing.T) {
	(&gateway.Session{}).Farewell(farewell)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sessions := make(chan *gateway.Session, 1)
	p := fakeProxy(ctx, t, answerQueries, func(p *proxy) {
		p.prepare = func(_ context.Context, s *gateway.Session) error { sessions <- s; return nil }
	})
	_, f := rawClient(t, p)
	terminate(t, f)
	require.NoError(t, p.serveErr(t))
	(<-sessions).Farewell(farewell)
}

// midRow is farewellProxy with a client that has read the start of the first of three rows,
// each larger than all buffers on the way.
func midRow(t *testing.T) (conn net.Conn, head []byte, tell func() (told <-chan struct{}), end func()) {
	t.Helper()
	cell := bytes.Repeat([]byte("x"), 8<<20)
	conn, f, tell, end := farewellProxy(t, func(b *pgproto3.Backend) {
		if _, err := b.Receive(); err != nil {
			return
		}
		for range 3 {
			b.Send(&pgproto3.DataRow{Values: [][]byte{cell}})
		}
		_ = b.Flush()
		_, _ = b.Receive() // until the end of the session
	})
	send(t, f, &pgproto3.Query{String: "select big"})
	head = make([]byte, 1<<10)
	_, err := io.ReadFull(conn, head)
	require.NoError(t, err)
	return conn, head, tell, end
}

// A client that stopped in the middle of a row holds the FATAL up only until its session
// ends, which the gateway does without waiting for it.
func TestPostgresFarewellToStalledClient(t *testing.T) {
	_, _, tell, end := midRow(t)
	told := tell()
	end()
	select {
	case <-told:
	case <-time.After(5 * time.Second):
		t.Fatal("the FATAL still waits")
	}
}

// The FATAL waits for the end of the message that is on its way, however large it is: the
// client reads every message whole.
func TestPostgresFarewellInLargeAnswer(t *testing.T) {
	conn, head, tell, end := midRow(t)
	told := tell()
	select {
	case <-told:
		t.Fatal("the FATAL is in the middle of a row")
	case <-time.After(200 * time.Millisecond):
	}
	go func() {
		<-told
		time.Sleep(100 * time.Millisecond) // the database goes on
		end()
	}()
	got, _ := io.ReadAll(io.MultiReader(bytes.NewReader(head), conn))
	var types []byte
	var last []byte
	for in := got; len(in) > 0; {
		n := int(binary.BigEndian.Uint32(in[1:5]))
		require.LessOrEqual(t, n+1, len(in), "a message is cut after %q", types)
		types, last, in = append(types, in[0]), in[1:n+1], in[n+1:]
	}
	require.Contains(t, []string{"DE", "DDE", "DDDE"}, string(types), "whole rows, then the FATAL as the last message")
	require.Contains(t, string(last), farewell)
}
