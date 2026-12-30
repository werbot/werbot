package pgconnector

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	postgresv1 "github.com/werbot/werbot/gen/werbot/connector/postgres/v1"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// requireLimit reads up to the FATAL of the bound want, which ends the
// session, and returns the messages of the errors before it.
func requireLimit(t *testing.T, p *proxy, f *pgproto3.Frontend, want *limitErr) (before []string) {
	t.Helper()
	for {
		msg, err := f.Receive()
		require.NoError(t, err)
		e, ok := msg.(*pgproto3.ErrorResponse)
		if ok && e.Severity == "FATAL" {
			require.Equal(t, [2]string{"54000", "werbot: " + want.msg}, [2]string{e.Code, e.Message})
			break
		}
		if ok {
			before = append(before, e.Message)
		}
	}
	require.ErrorIs(t, p.serveErr(t), want, "the session ends")
	return before
}

// What the query log keeps of the operations that wait for a reply is bounded
// in bytes as its lines have them. The operation past it does not go to the
// database and, when no reply frees room for it, ends the session; each one
// before it has its line, whole.
func TestWaitingBytesLimit(t *testing.T) {
	shortRoomTick(t, 100*time.Millisecond)
	k := strings.Repeat("v", 60<<10)
	extended := func(params ...[]byte) []pgproto3.FrontendMessage {
		return []pgproto3.FrontendMessage{&pgproto3.Bind{PreparedStatement: "s", Parameters: params}, &pgproto3.Execute{}}
	}
	for name, tc := range map[string]struct {
		first []pgproto3.FrontendMessage
		each  func(i int) []pgproto3.FrontendMessage
		size  int // of each in the log, about
	}{
		"different texts": {each: func(i int) []pgproto3.FrontendMessage {
			return []pgproto3.FrontendMessage{&pgproto3.Query{String: fmt.Sprintf("%06d%s", i, k)}}
		}, size: 60 << 10},
		"texts the log escapes": {each: func(i int) []pgproto3.FrontendMessage {
			return []pgproto3.FrontendMessage{&pgproto3.Query{String: fmt.Sprintf("%06d%s", i, strings.Repeat("<", 60<<10))}}
		}, size: 6 * 60 << 10},
		"one prepared text": {first: []pgproto3.FrontendMessage{&pgproto3.Parse{Name: "s", Query: k}},
			each: func(int) []pgproto3.FrontendMessage { return extended() }, size: 60 << 10},
		"parameters": {first: []pgproto3.FrontendMessage{&pgproto3.Parse{Name: "s", Query: "select $1"}},
			each: func(int) []pgproto3.FrontendMessage { return extended([]byte(k)) }, size: 60 << 10},
	} {
		t.Run(name, func(t *testing.T) {
			db := newFakeDB(t, nil, func(b *pgproto3.Backend, _ net.Conn, _ *pgproto3.StartupMessage) {
				if fakeLogin(b) {
					fakeLoop(b, func(pgproto3.FrontendMessage) {})
				}
			})
			record := true
			cfg := &postgresv1.Config{Host: "127.0.0.1", Port: db.port, Database: "main", Username: "app", Sslmode: "disable", RecordParams: &record}
			p := serveProxy(t.Context(), t, testResource(t, cfg), passwordSecret(marker))
			conn, f := rawClient(t, p)
			require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
			for _, m := range tc.first {
				f.Send(m)
			}
			fits := maxWaiting / tc.size
			for i := range fits + 1 { // no more: the client reads the FATAL
				for _, m := range tc.each(i) {
					f.Send(m)
				}
			}
			require.NoError(t, f.Flush())
			requireLimit(t, p, f, errWaiting)
			es := p.rec.Entries()
			require.InDelta(t, fits, len(es), 2)
			for _, e := range es {
				require.Equal(t, [2]string{"allow", noReply}, [2]string{e.Decision, e.Error})
				require.GreaterOrEqual(t, len(e.Text)+len(strings.Join(e.Params, "")), 60<<10)
			}
		})
	}
}

// A reply gives its operation's bytes back, and it reaches the client however
// much waits behind it.
func TestWaitingBytesGivenBack(t *testing.T) {
	const rounds, each = 4, 120 // of 60 KiB: about 7 MiB wait
	p := fakeProxy(t.Context(), t, func(b *pgproto3.Backend) {
		n := 0
		fakeLoop(b, func(pgproto3.FrontendMessage) {
			if n++; n%each != 0 {
				return
			}
			for range each {
				b.Send(&pgproto3.CommandComplete{CommandTag: []byte("SELECT 1")})
				b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
			}
			_ = b.Flush()
		})
	})
	conn, f := rawClient(t, p)
	require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
	text := strings.Repeat("v", 60<<10)
	for range rounds {
		for range each {
			f.Send(&pgproto3.Query{String: text})
		}
		require.NoError(t, f.Flush())
		for range each {
			untilReady(t, f)
		}
	}
	require.NoError(t, conn.Close())
	for _, e := range p.entries(t) {
		require.Empty(t, e.Error)
	}
}

// valuesText is a statement of about 60 KiB that returns nothing.
func valuesText(i int) string {
	return fmt.Sprintf("select %d where false /* %s */", i, strings.Repeat("v", 60<<10))
}

// A client that sends a bulk load ahead and reads only then either gets all
// its replies, or the message of the bound: it never waits for ever. The
// database itself waits for a Sync before it sends the replies of a batch,
// unless it gets a Flush, and after an error it skips what comes up to that Sync.
func TestBulkLoadSentAhead(t *testing.T) {
	shortRoomTick(t, 500*time.Millisecond)
	batch := func(first string, n int, end ...pgproto3.FrontendMessage) []pgproto3.FrontendMessage {
		var ms []pgproto3.FrontendMessage
		for i := range n {
			text := valuesText(i)
			if i == 0 && first != "" {
				text = first
			}
			ms = append(ms, &pgproto3.Parse{Query: text}, &pgproto3.Bind{}, &pgproto3.Execute{})
		}
		return append(ms, end...)
	}
	over := maxWaiting/(60<<10) + 1
	for name, tc := range map[string]struct {
		msgs  []pgproto3.FrontendMessage
		fatal bool
		told  []string // the errors before the FATAL
		lines int
	}{
		"within the bound":        {msgs: batch("", 120, &pgproto3.Sync{}), lines: 120},
		"past it":                 {msgs: batch("", 2*over, &pgproto3.Sync{}), lines: 2 * over},
		"past it, after an error": {msgs: batch("select 1/0", over+1), fatal: true, told: []string{"division by zero"}},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, secret := realPG(t)
			p := serveProxy(t.Context(), t, testResource(t, cfg), secret)
			conn, f := rawLogin(t, p, cfg.GetDatabase())
			require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
			for _, m := range tc.msgs {
				f.Send(m)
			}
			require.NoError(t, f.Flush())
			if tc.fatal {
				start := time.Now()
				require.Equal(t, tc.told, requireLimit(t, p, f, errWaiting))
				require.Less(t, time.Since(start), (busyTicks-2)*roomTick, "it does not wait as for a statement that runs")
				return
			}
			untilReady(t, f)
			require.NoError(t, conn.Close())
			require.Len(t, p.entries(t), tc.lines)
		})
	}
}

// A session with as much waiting as may ends at once when the client leaves
// and when its access is over, with every line.
func TestFullQueueEnds(t *testing.T) {
	const n = 135 // of 60 KiB: just below maxWaiting
	for how, end := range map[string]func(net.Conn, context.CancelFunc){
		"the client leaves":  func(conn net.Conn, _ context.CancelFunc) { _ = conn.Close() },
		"the access is over": func(_ net.Conn, cancel context.CancelFunc) { cancel() },
	} {
		t.Run(how, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			full, got := make(chan struct{}), 0
			p := fakeProxy(ctx, t, func(b *pgproto3.Backend) {
				fakeLoop(b, func(pgproto3.FrontendMessage) {
					if got++; got == n {
						close(full)
					}
				})
			})
			conn, f := rawClient(t, p)
			for i := range n {
				f.Send(&pgproto3.Query{String: valuesText(i)})
			}
			require.NoError(t, f.Flush())
			<-full
			start := time.Now()
			end(conn, cancel)
			es := p.entries(t)
			assert.Less(t, time.Since(start), 5*time.Second)
			require.Len(t, es, n)
			for i, e := range es {
				require.Equal(t, valuesText(i), e.Text)
			}
		})
	}
}

// The bytes of an operation are at least those its texts have in the JSON of its line.
func TestLineBytes(t *testing.T) {
	size := func(v any) int {
		b, err := json.Marshal(v)
		require.NoError(t, err)
		return len(b)
	}
	for _, s := range []string{"select 1", "привет, 世界", "<&>", `a"b\c`, "\x00\x1f\n\t", "\xff\xfea", "\u2028\u2029", strings.Repeat("\xd0", 100)} {
		require.GreaterOrEqual(t, lineBytes(s), size(s)-len(`""`), "%q", s)
		require.LessOrEqual(t, lineBytes(s), 6*len(s), "%q", s)
	}
	require.Equal(t, len("select 1"), lineBytes("select 1"))

	long := strings.Repeat("<", 1000)
	many := append(slices.Repeat([]string{"a"}, 200), long)
	for name, e := range map[string]dbproxy.Entry{"text": {Text: long}, "statement": {Statement: long}, "database": {DB: long},
		"error": {Error: long}, "params": {Params: many}, "tables": {Tables: many}, "policies": {PolicyIDs: many}} {
		it := item{log: true, entry: e}
		require.GreaterOrEqual(t, it.lineSize(), size(e)+100, name) // 100: the fields of every line
		require.Zero(t, it.keptSize(), name)
		it.log = false
		require.Zero(t, it.lineSize(), name)
	}

	e := dbproxy.Entry{Text: "text", Statement: "name", Params: []string{"a", "bc"}}
	require.Equal(t, len("text"+"name"+"abc"), (&item{kind: 'P', entry: e}).keptSize())
	require.Equal(t, len("name"+"abc"), (&item{kind: 'B', entry: e}).keptSize(), "its text is the statement's")
}
