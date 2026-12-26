package gateway_test

import (
	"context"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// leftClient is the stream of a client that leaves with the first output that it gets,
// while its input goes on.
type leftClient struct {
	connectortest.Endless
	leave func()
}

func (c leftClient) Write([]byte) (int, error) { c.leave(); return 0, io.EOF }
func (leftClient) Close() error                { return nil }

// sentConn counts the bytes that it sent.
type sentConn struct {
	net.Conn
	sent atomic.Int64
}

func (c *sentConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.sent.Add(int64(n))
	return n, err
}

// TestTargetConnectionEndsAfterTheClientLeft: when the access ends while the target still
// takes the input of a client that has left, the connection to the target closes at once
// and gets no more of it.
func TestTargetConnectionEndsAfterTheClientLeft(t *testing.T) {
	causes := gateway.EndCauses()
	revoke := causes[slices.IndexFunc(causes, func(c gateway.EndCause) bool { return c.Name == "access revoked" })].Now
	for name, revoke := range map[string]func(*testing.T, *gateway.EndGateway){"access revoked": revoke, "time of a grant": nil} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			far := serveTCP(t, func(c net.Conn) { // takes at most 16 MiB of input a second
				_, _ = io.WriteString(c, "line\n")
				for b := make([]byte, 64<<10); ; time.Sleep(4 * time.Millisecond) {
					if _, err := c.Read(b); err != nil {
						return
					}
				}
			})
			tap := connectortest.NewTap(t, sshtest.StartTarget(t, endPassword, nil).Addr)
			host, port := splitAddr(t, tap.Addr)
			conn := &sentConn{}
			g := gateway.NewEndGateway(t, true, func(ctx context.Context, network, address string) (_ net.Conn, err error) {
				conn.Conn, err = (&net.Dialer{}).DialContext(ctx, network, address)
				return conn, err
			})
			end := time.Now().Truncate(time.Second).Add(4 * time.Second) // before leaveDrain ends the session
			if revoke == nil {
				g.GrantUntil(t, end)
			}
			left := make(chan struct{})
			done := g.Run(t.Context(), t, realConnectors["ssh"], func(s *gateway.Session) {
				s.Kind, s.Stream = gateway.KindStream, leftClient{leave: sync.OnceFunc(func() { close(left) })}
				sshSession(nil)(s, host, port)
				s.Target = far
			})
			<-left
			time.Sleep(time.Second) // the buffers fill
			at := conn.sent.Load()
			require.Eventually(t, func() bool { return conn.sent.Load() > at }, 1500*time.Millisecond, time.Millisecond, "no input goes on")
			require.Equal(t, 1, tap.State().Open, "positive control")

			if revoke != nil {
				revoke(t, g)
			} else {
				require.True(t, time.Now().Before(end), "the grant ended before the test was ready")
				time.Sleep(time.Until(end))
			}
			require.Eventually(t, func() bool { return tap.State().Open == 0 }, endWithin, time.Millisecond, "the connection to the target is open")
			sent := conn.sent.Load()
			require.NoError(t, <-done)
			require.Eventually(t, func() bool { return slices.Equal(g.Ended(), []string{"access_revoked"}) }, 5*time.Second, time.Millisecond)
			time.Sleep(100 * time.Millisecond)
			assert.Equal(t, sent, conn.sent.Load(), "input after the end")
			assert.Equal(t, 1, tap.State().Used, "a new connection after the end")
		})
	}
}

// resetConn is a connection whose input brings a reset once the target has closed it.
type resetConn struct {
	net.Conn
	reset atomic.Bool
}

func (c *resetConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	if err != nil {
		c.reset.Store(true)
		return n, syscall.EPIPE
	}
	return n, nil
}

// TestUnreadAnswerEndsWithTheAccess: the target has closed, and its answer waits for a client
// that is there, has sent a byte and does not read. The session goes on, and whatever ends
// it closes the client's stream at once.
func TestUnreadAnswerEndsWithTheAccess(t *testing.T) {
	for _, cause := range gateway.EndCauses() {
		t.Run(cause.Name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var conn *resetConn
				g := gateway.NewEndGateway(t, true, func(context.Context, string, string) (net.Conn, error) {
					near, far := net.Pipe()
					go func() { _, _ = io.WriteString(far, "answer"); _ = far.Close() }()
					conn = &resetConn{Conn: near}
					return conn, nil
				})
				if cause.Before != nil {
					cause.Before(t, g)
				}
				f := newFront(t)
				done := g.Run(t.Context(), t, realConnectors["tcp"], func(s *gateway.Session) {
					f.as(s, gateway.KindStream)
					tcpSession(s, "10.0.0.5", 5432)
				})
				synctest.Wait()
				send(t, f, []byte("x"))
				time.Sleep(10 * time.Second) // longer than input has after a client left
				synctest.Wait()
				require.True(t, conn.reset.Load(), "the byte met a target that has closed")
				require.Empty(t, done, "positive control: the session goes on")

				if cause.Now != nil {
					cause.Now(t, g)
				}
				time.Sleep(cause.After)
				synctest.Wait()
				require.Len(t, done, 1, "the session goes on after its end")
				assert.Equal(t, []string{cause.Reason}, g.Ended())
				got, _ := io.ReadAll(f.user)
				assert.Empty(t, got, "output after the end")
			})
		})
	}
}
