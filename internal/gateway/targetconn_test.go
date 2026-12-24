package gateway

import (
	"context"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

// A connection of a session keeps what connectors ask of its socket, closes with the
// session, and is forgotten once its connector closed it: a session with many dials does
// not keep them all.
func TestDialWithin(t *testing.T) {
	tcp, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer tcp.Close()
	udp, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer udp.Close()
	ctx, end := context.WithCancel(t.Context())
	dial := dialWithin(ctx, (&net.Dialer{}).DialContext)
	open := func(network, addr string) net.Conn {
		c, err := dial(t.Context(), network, addr)
		require.NoError(t, err)
		require.Implements(t, (*syscall.Conn)(nil), c)
		return c
	}

	c := open("tcp", tcp.Addr().String())
	require.Implements(t, (*closeWriter)(nil), c)
	require.NoError(t, c.Close())
	require.False(t, c.(tcpTarget).forget(), "forgotten")
	c = open("udp", udp.LocalAddr().String())
	require.NoError(t, c.Close())
	require.False(t, c.(udpTarget).forget(), "forgotten")

	running := []net.Conn{open("tcp", tcp.Addr().String()), open("udp", udp.LocalAddr().String())}
	end()
	for _, c := range running {
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second)) // fails on a closed one
		_, err := c.Read(make([]byte, 1))
		require.ErrorIs(t, err, net.ErrClosed)
	}
	_, err = dial(ctx, "tcp", tcp.Addr().String())
	require.ErrorIs(t, err, context.Canceled)
	c, err = dial(t.Context(), "tcp", tcp.Addr().String()) // connected after the end
	require.Nil(t, c)
	require.ErrorIs(t, err, net.ErrClosed)
}

// Every connection that a connector dials closes with the session, not only the first.
func TestSessionClosesAllItsConnections(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		e := newPipeEnv(t, 10)
		s := e.open(t, "blocker", KindExec)
		s.Dial = func(context.Context, string, string) (net.Conn, error) {
			near, far := net.Pipe()
			t.Cleanup(func() { _ = far.Close() })
			return near, nil
		}
		var closed atomic.Int32
		done := make(chan error, 1)
		go func() {
			done <- e.p.Run(t.Context(), s, funcConn{typ: "blocker", kinds: []Kind{KindExec}, serve: func(ctx context.Context, s *Session) error {
				for range 2 {
					c, err := s.Dial(ctx, "tcp", "10.0.0.5:22")
					if err != nil {
						return err
					}
					go func() { _, _ = c.Read(make([]byte, 1)); closed.Add(1) }()
				}
				<-ctx.Done()
				return ctx.Err()
			}})
		}()
		synctest.Wait()
		require.Zero(t, closed.Load(), "positive control")
		e.p.active.Terminate(s.ID, "terminated")
		<-done
		synctest.Wait()
		require.EqualValues(t, 2, closed.Load())
	})
}
