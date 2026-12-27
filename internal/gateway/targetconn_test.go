package gateway

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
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

// Every end of a session either takes the access or does not: an end that nobody has
// decided about fails here.
func TestAccessTaken(t *testing.T) {
	taken := map[string]bool{"support_access": true, "access_revoked": true, "terminated": true, "policy_stale": true, "gateway_removed": true, "input_overflow": true,
		"max_duration": false, "idle_timeout": false, "gateway_shutdown": false}
	for _, c := range EndCauses() {
		want, decided := taken[c.Reason]
		require.True(t, decided, "%s: %s", c.Name, c.Reason)
		require.Equal(t, want, accessTaken(endCause(c.Reason)), "%s: %s", c.Name, c.Reason)
	}
	for _, cause := range []error{nil, errServed, context.Canceled, causeInternal, causeLost, ErrLogout, errForwardNotReady, endCause(EndReasonFilterFailed)} {
		require.False(t, accessTaken(cause), "%v", cause)
	}
	for _, cause := range []error{endCause(recorder.EndReasonRecordingUnavailable), endCause(endGateDenied), endCause("not listed")} {
		require.True(t, accessTaken(cause), "%v", cause)
	}
}

// What a connection still holds arrives after every end of its session that leaves the
// access. When the access is taken not one byte more goes to the target, whoever closes
// the connection.
func TestDialWithinUnsent(t *testing.T) {
	const size = 96 << 10
	for name, c := range map[string]struct {
		cause error
		taken bool
	}{
		"served":          {errServed, false},
		"the client left": {nil, false},
		"access revoked":  {causeRevoked, true},
		"terminated":      {endCause("terminated"), true},
		"no recording":    {endCause(recorder.EndReasonRecordingUnavailable), true},
		"input dropped":   {causeOverflow, true},
		"idle":            {causeIdle, false},
		"shutdown":        {causeShutdown, false},
		"signed out":      {ErrLogout, false},
	} {
		for closer, closes := range map[string]bool{"the session closes": false, "the connector closes": true} {
			t.Run(name+"/"+closer, func(t *testing.T) {
				t.Parallel()
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				require.NoError(t, err)
				defer ln.Close()
				ctx, end := context.WithCancelCause(t.Context())
				defer end(nil)
				near, err := dialWithin(ctx, (&net.Dialer{}).DialContext)(t.Context(), "tcp", ln.Addr().String())
				require.NoError(t, err)
				conn := near.(tcpTarget)
				require.NoError(t, conn.SetWriteBuffer(1<<20))
				far, err := ln.Accept()
				require.NoError(t, err)
				defer far.Close()
				require.NoError(t, far.(*net.TCPConn).SetReadBuffer(4<<10)) // so conn holds most of it
				_, err = conn.Write(make([]byte, size))
				require.NoError(t, err)

				if closes {
					require.True(t, conn.forget()) // only the connector is left to close it
				}
				end(c.cause)
				if closes {
					_, err = conn.Write([]byte("bye")) // the last words of a protocol
					require.Equal(t, c.taken, err != nil)
					n, err := CopyBuffer(conn, iotest.OneByteReader(strings.NewReader("bye"))) // as a connector relays
					require.Equal(t, c.taken, err != nil)
					require.Equal(t, c.taken, n == 0)
					require.NoError(t, conn.Close())
				}
				require.Eventually(t, func() bool { return errors.Is(conn.SetDeadline(time.Time{}), net.ErrClosed) }, 5*time.Second, time.Millisecond)
				require.NoError(t, far.SetReadDeadline(time.Now().Add(10*time.Second)))
				got, err := io.Copy(io.Discard, far)
				if c.taken {
					require.ErrorIs(t, err, syscall.ECONNRESET)
					require.Less(t, got, int64(size))
					return
				}
				require.NoError(t, err)
				require.GreaterOrEqual(t, got, int64(size))
			})
		}
	}
}

// A datagram that comes after the access is taken does not go out, also before the socket
// is closed.
func TestDialWithinUDP(t *testing.T) {
	far, err := net.ListenPacket("udp", "127.0.0.1:0")
	require.NoError(t, err)
	defer far.Close()
	for cause, sent := range map[error]error{causeRevoked: net.ErrClosed, causeIdle: nil} {
		ctx, end := context.WithCancelCause(t.Context())
		conn, err := dialWithin(ctx, (&net.Dialer{}).DialContext)(t.Context(), "udp", far.LocalAddr().String())
		require.NoError(t, err)
		require.True(t, conn.(udpTarget).forget()) // only the connector is left to close it
		end(cause)
		_, err = conn.Write([]byte("x"))
		require.ErrorIs(t, err, sent, "%v", cause)
		require.NoError(t, conn.Close())
	}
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
