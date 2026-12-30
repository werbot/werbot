package sftpproxy

import (
	"context"
	"fmt"
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/dbproxy"
	"github.com/werbot/werbot/internal/gateway/sftpproxy/sftptest"
)

// trapGuard panics in the decision of a stat, on the way of the client's requests, and in the
// line of a closed handle, on the way of the target's replies.
type trapGuard struct{ *fakeGuard }

func (g trapGuard) Check(ctx context.Context, op Op) (dbproxy.Verdict, error) {
	if op.Name == "stat" {
		panic("trap")
	}
	return g.fakeGuard.Check(ctx, op)
}

func (g trapGuard) Log(e dbproxy.Entry) {
	if e.Decision == "allow" && e.Error == "" {
		panic("trap")
	}
	g.fakeGuard.Log(e)
}

// A panic of either direction ends the other one and both streams, logs the handles still
// open and reaches the caller, which is the session's own goroutine.
func TestProxyPanicEndsSession(t *testing.T) {
	for name, do := range map[string]func(c *sftptest.Client){ // by where it panics
		"fromClient": func(c *sftptest.Client) { _, _, _ = c.Raw(cat([]byte{typeStat}, u32(77), str("x"))) },
		"fromTarget": func(c *sftptest.Client) {
			h, _ := c.Open("v", sftptest.FlagRead)
			_ = c.Close(h)
		},
	} {
		t.Run(name, func(t *testing.T) {
			target, _ := startFake(t, 3, fakeFS)
			cli, srv := net.Pipe()
			g := trapGuard{&fakeGuard{}}
			got := make(chan any, 1)
			go func() {
				defer func() { got <- recover() }()
				_ = Proxy(t.Context(), srv, target, g)
			}()
			c, err := sftptest.NewClient(cli)
			require.NoError(t, err)
			_, err = c.Open("u", sftptest.FlagWrite|sftptest.FlagCreat|sftptest.FlagTrunc)
			require.NoError(t, err)
			go do(c)
			select {
			case r := <-got:
				require.Contains(t, fmt.Sprint(r), ")."+name+"(", "the stack of the panic")
			case <-time.After(5 * time.Second):
				t.Fatal("Proxy did not return")
			}
			_, err = target.Write([]byte{0})
			require.ErrorIs(t, err, io.ErrClosedPipe)
			sameLog(t, g.fakeGuard, "open /home/u/u [write] allow bytes=0 sha= err=handle not closed")
		})
	}
}

// The request that a reply answers is taken under the lock, which a panic gives back: the end
// of the session needs it.
func TestTakeUnlocksOnPanic(t *testing.T) {
	p := &proxy{pending: map[uint32]*call{1: {typ: typeOpen, op: &checked{}}}} // no map for the handle
	require.Panics(t, func() { _, _, _ = p.take(packet{typ: typeHandle, id: 1}, response{handle: "h"}) })
	require.True(t, p.mu.TryLock())
	p.mu.Unlock()
}
