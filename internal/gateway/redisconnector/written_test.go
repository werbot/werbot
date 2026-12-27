package redisconnector

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/dbproxy"
)

// linesOf are the lines of g as "<text> <error>".
func linesOf(g *gw) (lines []string) {
	for _, e := range g.rec.Entries() {
		lines = append(lines, e.Text+" "+e.Error)
	}
	return lines
}

// TestLineOfAWrittenCommand: of the commands that go out together, those that the
// connection took to their last byte have a line, for the database can have run them;
// the one that lacks a byte, and those behind it, have none.
func TestLineOfAWrittenCommand(t *testing.T) {
	batch := []string{enc("GET", "cut"), enc("MULTI"), enc("SET", "k", "v"), enc("EXEC")}
	size := len(batch[0] + batch[1] + batch[2] + batch[3])
	for short := range size + 1 {
		want := []string{"PING "}
		for i, end := 0, 0; i < len(batch); i++ {
			if end += len(batch[i]); end <= size-short {
				want = append(want, []string{"GET cut ", "MULTI ", "SET k v ", "EXEC "}[i]+dbproxy.NoReply)
			}
		}
		conn := &connectortest.CutConn{Mark: "cut", Short: short}
		g := startGW(t, startFake(t).addr, gwOpts{dial: conn.Dial})
		c := g.client(t)
		require.Equal(t, "+PONG\r\n", c.do(t, "PING"))
		c.send(t, batch[0]+batch[1]+batch[2]+batch[3])
		_ = g.ended(t)
		require.Equal(t, want, linesOf(g), "%d bytes short", short)
	}
}

// TestLineOfAWrittenLongCommand: the same for a command longer than the write buffer, which
// goes out in several writes, alone or behind another.
func TestLineOfAWrittenLongCommand(t *testing.T) {
	for _, first := range []string{"", enc("MULTI")} {
		for short, want := range map[int]int{0: 1, 1: 0} {
			conn := &longCut{left: len(first) + len(enc("SET", "cut", strings.Repeat("v", 4*bufSize))) - short}
			g := startGW(t, startFake(t).addr, gwOpts{dial: conn.dial})
			c := g.client(t)
			require.Equal(t, "+PONG\r\n", c.do(t, "PING"))
			conn.on.Store(true)
			c.send(t, first+enc("SET", "cut", strings.Repeat("v", 4*bufSize))+enc("GET", "k"))
			_ = g.ended(t)
			n := 0
			for _, e := range g.rec.Entries() {
				require.NotEqual(t, "GET k", e.Text)
				if strings.HasPrefix(e.Text, "SET cut v") {
					n++
					require.Equal(t, dbproxy.NoReply, e.Error)
				}
			}
			require.Equal(t, want, n, "%d bytes short behind %q", short, first)
		}
	}
}

// longCut is a connection that, once on, takes left bytes more, gives them to nobody and breaks.
type longCut struct {
	net.Conn
	on   atomic.Bool
	left int
}

func (c *longCut) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	nc, err := tcpDial(ctx, network, addr)
	c.Conn = nc
	return c, err
}

func (c *longCut) Write(p []byte) (int, error) {
	if !c.on.Load() {
		return c.Conn.Write(p)
	}
	n := min(len(p), c.left)
	if c.left -= n; n == len(p) {
		return n, nil
	}
	_ = c.Close()
	return n, syscall.EPIPE
}

// TestLineOfAWrittenCommandPassing: the same where frames pass through and a line does not
// wait for a reply.
func TestLineOfAWrittenCommandPassing(t *testing.T) {
	for short, want := range map[int][]string{0: {"SUBSCRIBE news ", "SUBSCRIBE cut "}, 1: {"SUBSCRIBE news "}} {
		conn := &connectortest.CutConn{Mark: "cut", Short: short}
		g := startGW(t, startFake(t).addr, gwOpts{dial: conn.Dial})
		c := g.client(t)
		c.do(t, "SUBSCRIBE", "news")
		c.send(t, enc("SUBSCRIBE", "cut"))
		_ = g.ended(t)
		require.Equal(t, want, linesOf(g), "%d bytes short", short)
	}
}

// TestLineOfAWrittenWrite: the same for an approved write, which has a connection of its own.
func TestLineOfAWrittenWrite(t *testing.T) {
	for short, want := range map[int][]string{0: {"SET cut v " + dbproxy.NoReply}, 1: nil} {
		g := startGW(t, startFake(t).addr, gwOpts{hooks: writeHooks(new([]string)), secret: agentPass,
			dial: func(ctx context.Context, network, address string) (net.Conn, error) {
				return (&connectortest.CutConn{Mark: "cut", Short: short}).Dial(ctx, network, address)
			}})
		c := g.client(t)
		c.send(t, enc("SET", "cut", "v"))
		_ = g.ended(t)
		require.Equal(t, want, linesOf(g), "%d bytes short", short)
	}
}

// TestNoLineOfAHeldCommand: a command that waits in the gateway for the rest of the next
// one never reached the database when the session is ended.
func TestNoLineOfAHeldCommand(t *testing.T) {
	f := startFake(t)
	g := startGW(t, f.addr, gwOpts{})
	c := g.client(t)
	require.Equal(t, "+PONG\r\n", c.do(t, "PING"))
	c.send(t, enc("SET", "k", "v")+"*2\r\n$3\r\nGE")
	time.Sleep(100 * time.Millisecond)
	g.stop()
	_ = g.ended(t)
	require.Equal(t, []string{"PING "}, linesOf(g))
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Equal(t, []string{"PING"}, f.cmds[len(f.cmds)-1].args, "the last that the database got")
}
