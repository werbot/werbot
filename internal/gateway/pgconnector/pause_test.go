package pgconnector

import (
	"context"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// shortRoomTick shrinks roomTick to d for the test.
func shortRoomTick(t *testing.T, d time.Duration) {
	prev := roomTick
	roomTick = d
	t.Cleanup(func() { roomTick = prev })
}

// A client that sends a batch faster than the database runs it, and reads
// meanwhile, is slowed down at either bound: its batch passes whole, and each
// statement has its line.
func TestPauseSlowBatch(t *testing.T) {
	for name, tc := range map[string]struct {
		mode    string // of pgx
		first   int    // seconds the first statement takes; the others wait behind it
		n, size int
		ms      float64 // each other statement takes the database, about
	}{
		"past the bytes, short texts": {mode: "cache_statement", first: 1, n: 20000, size: 1000, ms: 0.5},
		"past the bytes, long texts":  {mode: "cache_statement", first: 1, n: 400, size: 60 << 10, ms: 5}, // their replies alone never fill the database's buffer
		"past the messages":           {mode: "exec", first: 1, n: 30000},
		"behind a long statement":     {mode: "cache_statement", first: 20, n: 400, size: 60 << 10},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cfg, secret := realPG(t)
			record := true
			cfg.RecordParams = &record
			p := serveProxy(t.Context(), t, testResource(t, cfg), secret)
			conn, err := pgx.Connect(t.Context(), p.connectURL(cfg.GetDatabase())+"&default_query_exec_mode="+tc.mode)
			require.NoError(t, err)
			text := "select $1::text"
			if tc.size > 0 {
				text = fmt.Sprintf("select $1::text from pg_sleep(%g) /* %s */", tc.ms/1000, strings.Repeat("v", tc.size))
			}
			b := &pgx.Batch{}
			b.Queue(fmt.Sprintf("select pg_sleep(%d)", tc.first))
			for i := range tc.n {
				b.Queue(text, strconv.Itoa(i))
			}
			require.NoError(t, conn.SendBatch(t.Context(), b).Close())
			require.NoError(t, conn.Close(t.Context()))
			es := p.entries(t)
			require.Len(t, es, tc.n+1)
			for i, e := range es[1:] {
				require.Equal(t, [3]string{"allow", "", strconv.Itoa(i)}, [3]string{e.Decision, e.Error, strings.Join(e.Params, ",")})
				if e.Text != text { // not Equal: it would print the texts
					t.Fatalf("line %d has another text", i)
				}
			}
		})
	}
}

// The database reads the gateway's Flush in a COPY FROM STDIN as nothing.
func TestFlushInCopy(t *testing.T) {
	cfg, secret, _ := tableDB(t)
	var flushed atomic.Int32
	p := serveProxy(t.Context(), t, testResource(t, cfg), secret, countFlushes(&flushed))
	_, f := rawLogin(t, p, cfg.GetDatabase())
	send(t, f, &pgproto3.Parse{Query: "copy t from stdin /* " + strings.Repeat("v", 64<<10) + " */"}, &pgproto3.Bind{}, &pgproto3.Execute{},
		&pgproto3.CopyData{Data: []byte("2\t")}, &pgproto3.CopyData{Data: []byte("2\n")}, &pgproto3.CopyDone{}, &pgproto3.Sync{})
	require.Equal(t, 1, untilReady(t, f)["C"])
	send(t, f, &pgproto3.Query{String: "select * from t"})
	require.Equal(t, 2, untilReady(t, f)["D"])
	terminate(t, f)
	require.EqualValues(t, 2, flushed.Load(), "behind the Parse and, in the COPY, behind the Execute")
	require.EqualValues(t, len("2\t2\n"), p.entries(t)[0].Bytes)
}

// countFlushes counts in n the Flush messages that end a write to the database or stand alone in it.
func countFlushes(n *atomic.Int32) func(*proxy) {
	return func(p *proxy) {
		p.prepare = func(_ context.Context, s *gateway.Session) error {
			dial := s.Dial
			s.Dial = func(ctx context.Context, network, address string) (net.Conn, error) {
				c, err := dial(ctx, network, address)
				return &flushCounter{Conn: c, n: n}, err
			}
			return nil
		}
	}
}

type flushCounter struct {
	net.Conn
	n *atomic.Int32
}

func (c *flushCounter) Write(b []byte) (int, error) {
	c.n.Add(int32(strings.Count(string(b), string(flushMessage)))) //nolint:gosec // a test
	return c.Conn.Write(b)
}

// paused is a session whose client sent more than may wait to a database that
// answers nothing.
type paused struct {
	*proxy
	conn  net.Conn
	f     *pgproto3.Frontend
	gone  chan struct{} // of the session
	got   atomic.Int32  // queries the database has
	fits  int           // of them
	dbEnd chan struct{} // the database read all the gateway sent
}

func pause(ctx context.Context, t *testing.T) *paused {
	t.Helper()
	text := func(i int) string { return fmt.Sprintf("%06d%s", i, strings.Repeat("v", 60<<10)) }
	one := &item{log: true, entry: dbproxy.Entry{Text: text(0), DB: "main"}}
	s := &paused{gone: make(chan struct{}), dbEnd: make(chan struct{}), fits: maxWaiting / one.lineSize()}
	full := make(chan struct{})
	s.proxy = fakeProxy(ctx, t, func(b *pgproto3.Backend) {
		defer close(s.dbEnd)
		fakeLoop(b, func(msg pgproto3.FrontendMessage) {
			if _, ok := msg.(*pgproto3.Query); !ok {
				t.Errorf("%T: a query needs no Flush", msg)
			} else if s.got.Add(1) == int32(s.fits) { //nolint:gosec // small
				close(full)
			}
		})
	}, func(p *proxy) {
		p.prepare = func(_ context.Context, gs *gateway.Session) error { gs.Gone = s.gone; return nil }
	})
	s.conn, s.f = rawClient(t, s.proxy)
	for i := range s.fits + 1 {
		s.f.Send(&pgproto3.Query{String: text(i)})
	}
	require.NoError(t, s.f.Flush())
	select {
	case <-full:
	case <-time.After(10 * time.Second):
		t.Fatal("the database did not get what fits")
	}
	return s
}

// The end of the access, and with it the stop of the gateway, ends a pause at
// once, and so does a client that left, if the front tells; else the pause
// ends when the database ran nothing to its end for a minute. Each statement
// the database has got a line, and the one past the bound went nowhere.
func TestPauseEnds(t *testing.T) {
	for name, tc := range map[string]struct {
		end  func(s *paused, cancel context.CancelFunc)
		tick time.Duration // 0: at once
		err  error
	}{
		"the access is over":            {end: func(_ *paused, cancel context.CancelFunc) { cancel() }},
		"the client left":               {end: func(s *paused, _ context.CancelFunc) { close(s.gone) }},
		"the client left, nobody tells": {end: func(s *paused, _ context.CancelFunc) { _ = s.conn.Close() }, tick: 100 * time.Millisecond, err: errWaiting},
	} {
		t.Run(name, func(t *testing.T) {
			if tc.tick > 0 {
				shortRoomTick(t, tc.tick)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			start := time.Now()
			s := pause(ctx, t)
			paused := time.Now()
			tc.end(s, cancel)
			require.ErrorIs(t, s.serveErr(t), tc.err)
			if tc.tick == 0 {
				require.Less(t, time.Since(paused), roomTick)
			} else {
				require.GreaterOrEqual(t, time.Since(start), busyTicks*tc.tick, "not before")
			}
			<-s.dbEnd
			require.EqualValues(t, s.fits, s.got.Load())
			require.Len(t, s.rec.Entries(), s.fits)
		})
	}
}

// A client that sends everything before it reads leaves the replies in the
// gateway: no reply frees room, and the message of the bound cannot reach it
// either. The session ends all the same, soon.
func TestPauseUnread(t *testing.T) {
	shortRoomTick(t, 300*time.Millisecond)
	row := []byte(strings.Repeat("r", 1<<20))
	p := fakeProxy(t.Context(), t, func(b *pgproto3.Backend) {
		fakeLoop(b, func(msg pgproto3.FrontendMessage) {
			if _, ok := msg.(*pgproto3.Execute); ok {
				b.Send(&pgproto3.DataRow{Values: [][]byte{row}})
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
				_ = b.Flush()
			}
		})
	})
	_, f := rawClient(t, p)
	f.Send(&pgproto3.Parse{Name: "s", Query: valuesText(0)})
	for range 2 * maxWaiting / (60 << 10) {
		f.Send(&pgproto3.Bind{PreparedStatement: "s"})
		f.Send(&pgproto3.Execute{})
	}
	require.NoError(t, f.Flush())
	start := time.Now()
	require.ErrorIs(t, p.serveErr(t), errWaiting)
	require.Less(t, time.Since(start), (busyTicks-2)*roomTick, "it does not wait as for a statement that runs")
}

// slowReader reads at most rate bytes a second, and stands still for stall after
// each while of reading.
type slowReader struct {
	net.Conn
	rate         int
	while, stall time.Duration
	since        time.Time // it stood still last
}

func (c *slowReader) Read(b []byte) (int, error) {
	n, err := c.Conn.Read(b[:min(len(b), 64<<10)])
	time.Sleep(time.Duration(n) * time.Second / time.Duration(c.rate))
	if time.Since(c.since) > c.while {
		time.Sleep(c.stall)
		c.since = time.Now()
	}
	return n, err
}

// A client that reads a large result slowly is no such client: what it takes
// shows that, in one reply as in many, however long that lasts. The time
// counts from the last it took.
func TestPauseSlowReader(t *testing.T) {
	shortRoomTick(t, time.Second)
	for name, tc := range map[string]struct {
		rows, size int // of the first result; far longer to read than the time without progress
		conn       slowReader
		hooks      gateway.SessionHooks
	}{
		"many rows": {rows: 56, size: 1 << 20, conn: slowReader{rate: 4 << 20}},
		"one row":   {rows: 1, size: 56 << 20, conn: slowReader{rate: 4 << 20}},
		"one row that is masked": {rows: 1, size: 15 << 20, conn: slowReader{rate: 2 << 20},
			hooks: gateway.SessionHooks{Mask: func(b []byte) []byte { return b }}},
		"standstills": {rows: 30, size: 1 << 20, conn: slowReader{rate: 20 << 20, while: roomTick * 3 / 10, stall: roomTick * 3 / 2}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			row := []byte(strings.Repeat("r", tc.size))
			p := fakeProxy(t.Context(), t, func(b *pgproto3.Backend) {
				large := tc.rows
				fakeLoop(b, func(msg pgproto3.FrontendMessage) {
					switch msg.(type) {
					case *pgproto3.Parse:
						b.Send(&pgproto3.ParseComplete{})
					case *pgproto3.Bind:
						b.Send(&pgproto3.BindComplete{})
					case *pgproto3.Execute:
						for ; large > 0; large-- { // the first has them all
							b.Send(&pgproto3.DataRow{Values: [][]byte{row}})
							_ = b.Flush()
						}
						b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
					case *pgproto3.Sync:
						b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
					}
					_ = b.Flush()
				})
			}, withHooks(tc.hooks), func(p *proxy) {
				p.prepare = func(_ context.Context, s *gateway.Session) error {
					conn := s.Stream.(struct {
						io.Reader
						io.WriteCloser
					}).WriteCloser
					return conn.(*net.TCPConn).SetWriteBuffer(64 << 10) // with the other: the gateway sees what the client takes
				}
			})
			conn, _ := rawClient(t, p)
			require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(64<<10))
			slow := tc.conn
			slow.Conn, slow.since = conn, time.Now()
			f := pgproto3.NewFrontend(&slow, conn)
			n := 2 * maxWaiting / (60 << 10)
			f.Send(&pgproto3.Parse{Name: "s", Query: valuesText(0)})
			for range n {
				f.Send(&pgproto3.Bind{PreparedStatement: "s"})
				f.Send(&pgproto3.Execute{})
			}
			f.Send(&pgproto3.Sync{})
			go func() { _ = f.Flush() }()
			for done := false; !done; {
				msg, err := f.Receive()
				require.NoError(t, err)
				switch m := msg.(type) {
				case *pgproto3.ErrorResponse:
					t.Fatal(m.Message)
				case *pgproto3.ReadyForQuery:
					done = true
				}
			}
			terminate(t, f)
			require.Len(t, p.entries(t), n)
		})
	}
}

// A denial that comes at the bound waits like the rest, without holding up
// the replies it waits for.
func TestPauseDenied(t *testing.T) {
	warm(t)
	h, _ := newHooks(nil)
	long := " /* " + strings.Repeat("v", 60<<10) + " */"
	text := func(i int) string { return fmt.Sprintf("select %06d%s", i, long) }
	one := &item{log: true, entry: dbproxy.Entry{Text: text(0), DB: "main"}}
	n := maxWaiting / one.lineSize()
	p := fakeProxy(t.Context(), t, func(b *pgproto3.Backend) {
		got := 0
		fakeLoop(b, func(msg pgproto3.FrontendMessage) {
			if _, ok := msg.(*pgproto3.Query); !ok {
				return
			}
			if got++; got < n {
				return
			}
			time.Sleep(300 * time.Millisecond) // the denial waits
			for range n {
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 0")})
				b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			}
			_ = b.Flush()
		})
	}, withHooks(h))
	conn, f := rawClient(t, p)
	require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
	for i := range n {
		f.Send(&pgproto3.Query{String: text(i)})
	}
	f.Send(&pgproto3.Query{String: "drop table t" + long})
	require.NoError(t, f.Flush())
	got := trace(t, f, n+1)
	require.Equal(t, []string{"E 42501 werbot: query denied: not allowed (destructive)", "Z I"}, got[len(got)-2:])
	require.NoError(t, conn.Close())
	es := p.entries(t)
	require.Len(t, es, n+1)
	assert.Equal(t, "deny", es[n].Decision)
}
