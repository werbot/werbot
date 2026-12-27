package redisconnector

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// tap is a database connection that asks f before each write; it breaks with
// f's error.
type tap struct {
	net.Conn
	f func(b []byte) error
}

func (c tap) Write(b []byte) (int, error) {
	if err := c.f(b); err != nil {
		_ = c.Close()
		return 0, err
	}
	return c.Conn.Write(b)
}

// TestUnansweredIntegration: commands that wait for their replies when the
// session ends have one line each, in order, told as such; those that cannot be
// sent have none; what the gateway refused stays refused.
func TestUnansweredIntegration(t *testing.T) {
	old := drainTimeout
	drainTimeout = 50 * time.Millisecond
	t.Cleanup(func() { drainTimeout = old })
	for name, tc := range map[string]struct {
		send error // of the database connection
		end  func(g *gw, c *client, db net.Conn)
	}{
		"client leaves":       {end: func(_ *gw, c *client, _ net.Conn) { _ = c.nc.Close() }},
		"session ended":       {end: func(g *gw, _ *client, _ net.Conn) { g.stop() }},
		"database breaks off": {end: func(_ *gw, _ *client, db net.Conn) { _ = db.Close() }},
		"not sent":            {send: io.ErrClosedPipe, end: func(*gw, *client, net.Conn) {}},
	} {
		t.Run(name, func(t *testing.T) {
			sent := make(chan net.Conn, 1)
			g := startGW(t, standAddr(t, "WERBOT_TEST_REDIS"), gwOpts{secret: standPassword, hooks: denyDestructive("no flush"),
				dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
					nc, err := tcpDial(ctx, network, addr)
					return tap{nc, func(b []byte) error {
						if !bytes.Contains(b, []byte("BLPOP")) {
							return nil
						}
						sent <- nc
						return tc.send
					}}, err
				}})
			c := g.client(t)
			require.Equal(t, "+PONG\r\n", c.do(t, "PING"))
			c.send(t, enc("BLPOP", "werbot:it:none", "0")+enc("GET", "k")+enc("MULTI")+enc("FLUSHALL")+enc("EXEC"))
			select {
			case db := <-sent:
				time.Sleep(100 * time.Millisecond)
				tc.end(g, c, db)
			case <-time.After(5 * time.Second):
				t.Fatal("the commands were not sent")
			}
			_ = g.ended(t)
			var lines [][3]string
			for _, e := range g.rec.Entries() {
				lines = append(lines, [3]string{e.Text, e.Decision, e.Error})
			}
			refused := [3]string{"FLUSHALL", "deny", "werbot: query denied: no flush"}
			require.Contains(t, lines, refused, "told at once")
			lines = slices.DeleteFunc(lines, func(l [3]string) bool { return l == refused })
			want := [][3]string{
				{"PING", "allow", ""},
				{"BLPOP werbot:it:none 0", "allow", dbproxy.NoReply},
				{"GET k", "allow", dbproxy.NoReply},
				{"MULTI", "allow", dbproxy.NoReply},
				{"EXEC", "deny", "EXECABORT Transaction discarded because of previous errors."},
			}
			if tc.send != nil {
				want = slices.Delete(want, 1, 4)
			}
			require.Equal(t, want, lines)
		})
	}
}

// TestUnansweredWriteIntegration: an approved write of an agent runs on a
// connection of its own and has its line too when the session ends before the
// reply; the error of a database that did answer stays.
func TestUnansweredWriteIntegration(t *testing.T) {
	h := writeHooks(new([]string))
	h.WriteCredential = func(context.Context, string, [32]byte) (gateway.Secret, error) {
		return gateway.Secret{Kind: string(connector.CredentialPassword), Value: []byte(standPassword)}, nil
	}
	for key, want := range map[string]string{
		"werbot:it:none": dbproxy.NoReply,
		"werbot:it:text": "WRONGTYPE Operation against a key holding the wrong kind of value",
	} {
		sent, goOn := make(chan struct{}), make(chan struct{})
		g := startGW(t, standAddr(t, "WERBOT_TEST_REDIS"), gwOpts{secret: standPassword, hooks: h,
			dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
				nc, err := tcpDial(ctx, network, addr)
				return tap{nc, func(b []byte) error {
					if bytes.Contains(b, []byte("BLPOP")) {
						close(sent)
						<-goOn
					}
					return nil
				}}, err
			}})
		c := g.client(t)
		require.Equal(t, "+OK\r\n", c.do(t, "SET", "werbot:it:text", "v", "EX", "60"))
		c.send(t, enc("BLPOP", key, "0"))
		select {
		case <-sent:
		case <-time.After(5 * time.Second):
			t.Fatal("the write was not sent")
		}
		require.NoError(t, c.nc.(*net.TCPConn).SetLinger(0)) // the gateway's next write to the client fails
		_ = c.nc.Close()
		time.Sleep(100 * time.Millisecond)
		close(goOn)
		time.Sleep(100 * time.Millisecond)
		g.stop()
		_ = g.ended(t)
		es := g.rec.Entries()
		require.Len(t, es, 2)
		require.Empty(t, es[0].Error, "a write with its reply")
		require.Equal(t, []string{"BLPOP " + key + " 0", "allow", want}, []string{es[1].Text, es[1].Decision, es[1].Error})
		require.Positive(t, es[1].DurationUS)
	}
}

// TestRedisLargeCommandNotSent: a command past the write buffer whose write
// fails has no line, also where frames pass through.
func TestRedisLargeCommandNotSent(t *testing.T) {
	for _, first := range []string{"PING", "SUBSCRIBE"} {
		g := startGW(t, startFake(t).addr, gwOpts{dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			nc, err := tcpDial(ctx, network, addr)
			return tap{nc, func(b []byte) error {
				if bytes.Contains(b, []byte("SET")) {
					return io.ErrClosedPipe
				}
				return nil
			}}, err
		}})
		c := g.client(t)
		c.do(t, first, "news")
		c.send(t, enc("SET", "k", strings.Repeat("v", 4*bufSize)))
		_ = g.ended(t)
		es := g.rec.Entries()
		require.Len(t, es, 1, first)
		require.True(t, strings.HasPrefix(es[0].Text, first), first)
	}
}

// TestQueueUnanswered: a command that came once the queue closed is told with
// those before it, one that ends past what was sent only when it was refused; a
// reply of the gateway is no command.
func TestQueueUnanswered(t *testing.T) {
	q := newQueue(bufio.NewWriter(io.Discard))
	require.NoError(t, q.add(slot{e: dbproxy.Entry{Text: "GET a"}, end: 10}))
	require.NoError(t, q.local([]byte("+OK\r\n")))
	q.close()
	require.ErrorIs(t, q.add(slot{e: dbproxy.Entry{Text: "GET b"}, end: 20}), errClosed)
	require.ErrorIs(t, q.add(slot{e: dbproxy.Entry{Text: "GET c"}, end: 21}), errClosed)
	require.ErrorIs(t, q.add(slot{e: dbproxy.Entry{Text: "EXEC", Decision: "deny"}, end: 30}), errClosed)
	var texts []string
	q.unanswered(20, func(e dbproxy.Entry) { texts = append(texts, e.Text) })
	require.Equal(t, []string{"GET a", "GET b", "EXEC"}, texts)
}
