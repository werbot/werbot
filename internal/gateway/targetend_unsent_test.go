package gateway_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/pem"
	"io"
	"net"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgproto3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// lateTarget stands in front of a target. After hold it reads nothing from the gateway
// until release, and then slowly to the end.
type lateTarget struct {
	addr string
	conn chan *net.TCPConn
	held atomic.Bool
	cont chan struct{}
	got  bytes.Buffer // after release; read it after end
	end  chan error   // how the connection of the gateway ended for the target
}

func newLateTarget(t *testing.T, target string) *lateTarget {
	l := &lateTarget{conn: make(chan *net.TCPConn, 1), cont: make(chan struct{}), end: make(chan error, 1)}
	l.addr = serveTCP(t, func(c net.Conn) {
		_ = c.(*net.TCPConn).SetReadBuffer(4 << 10)
		up, err := net.Dial("tcp", target)
		if err != nil {
			return
		}
		defer up.Close()
		l.conn <- c.(*net.TCPConn)
		go func() { _, _ = io.Copy(c, up) }()
		_, err = io.Copy(up, c) // until hold
		if !l.held.Load() {
			l.end <- err
			return
		}
		<-l.cont
		_ = c.SetReadDeadline(time.Now().Add(20 * time.Second))
		for b := make([]byte, 8<<10); ; time.Sleep(5 * time.Millisecond) {
			n, err := c.Read(b)
			l.got.Write(b[:n])
			if err != nil {
				l.end <- err
				return
			}
		}
	})
	return l
}

// hold returns the connection of the gateway, from which nothing is read any more.
func (l *lateTarget) hold(t *testing.T) *net.TCPConn {
	c := <-l.conn
	time.Sleep(50 * time.Millisecond) // the target has what came before
	l.held.Store(true)
	require.NoError(t, c.SetReadDeadline(time.Now()))
	time.Sleep(50 * time.Millisecond)
	return c
}

// text is input that every protocol passes on as it is.
var text = func() []byte { b := make([]byte, 48<<10); _, _ = rand.Read(b); return []byte(hex.EncodeToString(b)) }()

type unsentCase struct {
	typ    string
	target func(t *testing.T) endTarget
	input  func(t *testing.T) []byte // carries text
}

func plain(*testing.T) []byte { return text }

func pgInput(t *testing.T) []byte {
	b, err := (&pgproto3.Query{String: "select '" + string(text) + "'"}).Encode(nil)
	require.NoError(t, err)
	return b
}

func redisInput(*testing.T) []byte {
	return []byte("*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$" + strconv.Itoa(len(text)) + "\r\n" + string(text) + "\r\n")
}

// silentTCP is a tcp target that takes all and answers nothing.
func silentTCP(t *testing.T) endTarget {
	return endTarget{addr: serveTCP(t, func(c net.Conn) { _, _ = io.Copy(io.Discard, c) }), session: tcpSession}
}

// silentForward is a stream of ssh to such a target.
func silentForward(t *testing.T) endTarget {
	far := silentTCP(t).addr
	return endTarget{addr: sshtest.StartTarget(t, endPassword, nil).Addr,
		session: sshSession(func(s *gateway.Session) { s.Target = far })}
}

// redisTLS is redisTarget behind TLS.
func redisTLS(t *testing.T) endTarget {
	srv := httptest.NewTLSServer(nil) // for its certificate
	t.Cleanup(srv.Close)
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	target := redisTarget(t)
	redis := target.addr
	target.addr = serveTCP(t, func(c net.Conn) {
		up, err := net.Dial("tcp", redis)
		if err != nil {
			return
		}
		defer up.Close()
		tc := tls.Server(c, srv.TLS)
		go func() { _, _ = io.Copy(tc, up) }()
		_, _ = io.Copy(up, tc)
	})
	target.session = func(s *gateway.Session, host string, port uint32) {
		resource(s, "redis", map[string]any{"host": host, "port": port, "tlsMode": "verify-full", "caPem": string(ca), "username": "app"})
	}
	return target
}

// dialLarge dials a connection that holds all of text.
func dialLarge(ctx context.Context, network, address string) (net.Conn, error) {
	nc, err := (&net.Dialer{}).DialContext(ctx, network, address)
	if err == nil {
		err = nc.(*net.TCPConn).SetWriteBuffer(1 << 20)
	}
	return nc, err
}

// unsent runs a session of c whose gateway holds most of the input for the target.
func unsent(t *testing.T, c unsentCase) (l *lateTarget, conn *net.TCPConn, f *front, g *gateway.EndGateway, done <-chan error) {
	target := c.target(t)
	l = newLateTarget(t, target.addr)
	host, port := splitAddr(t, l.addr)
	g = gateway.NewEndGateway(t, false, dialLarge)
	f = newFront(t)
	done = g.Run(t.Context(), t, realConnectors[c.typ], func(s *gateway.Session) {
		f.as(s, gateway.KindStream)
		target.session(s, host, port)
	})
	if target.greet != nil {
		target.greet(t, f)
	}
	go func() { _, _ = io.Copy(io.Discard, f.user) }()
	conn = l.hold(t)
	send(t, f, c.input(t))
	time.Sleep(200 * time.Millisecond) // the connector has written it
	require.Empty(t, done, "positive control: the session runs")
	return l, conn, f, g, done
}

func ended(t *testing.T, l *lateTarget, done <-chan error) error {
	t.Helper()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}
	close(l.cont)
	return <-l.end
}

// TestTakenAccessSendsNothingMore: when the access is taken, the target gets nothing of what
// the connection still holds, also under TLS.
func TestTakenAccessSendsNothingMore(t *testing.T) {
	for name, c := range map[string]unsentCase{
		"tcp":          {"tcp", silentTCP, plain},
		"telnet":       {"telnet", telnetTarget("port"), plain},
		"postgres":     {"postgres", postgresTarget, pgInput},
		"redis":        {"redis", redisTarget, redisInput},
		"redis, TLS":   {"redis", redisTLS, redisInput},
		"ssh, forward": {"ssh", silentForward, plain},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, _, _, g, done := unsent(t, c)
			g.Terminate()
			require.ErrorIs(t, ended(t, l, done), syscall.ECONNRESET)
			assert.Less(t, l.got.Len(), len(text))
			assert.Eventually(t, func() bool { return slices.Equal(g.Ended(), []string{"terminated"}) }, 5*time.Second, time.Millisecond)
		})
	}
}

// TestRegularEndSendsAll: a session that ends by itself leaves its target all input that it
// has passed on, however late and slowly the target takes it.
func TestRegularEndSendsAll(t *testing.T) {
	for name, c := range map[string]unsentCase{
		"tcp":      {"tcp", silentTCP, plain},
		"telnet":   {"telnet", telnetTarget("port"), plain},
		"postgres": {"postgres", postgresTarget, pgInput},
		"redis":    {"redis", redisTarget, redisInput},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			l, conn, f, g, done := unsent(t, c)
			require.NoError(t, conn.CloseWrite()) // the target has ended its output
			require.NoError(t, f.user.Close())
			require.ErrorIs(t, ended(t, l, done), io.EOF)
			_, rest, ok := bytes.Cut(l.got.Bytes(), text[:64])
			require.True(t, ok, "the target got %d bytes", l.got.Len())
			require.GreaterOrEqual(t, len(rest), len(text)-64, "the target got %d bytes", l.got.Len())
			assert.Equal(t, sha256.Sum256(text[64:]), sha256.Sum256(rest[:len(text)-64]))
			assert.Eventually(t, func() bool { return len(g.Ended()) == 1 }, 5*time.Second, time.Millisecond)
		})
	}
}

// TestTakenAccessLeavesOtherSessions: every session has its own SSH connection to the target,
// a remote forward too. When the access of one is taken, the others go on.
func TestTakenAccessLeavesOtherSessions(t *testing.T) {
	tg := sshtest.StartTarget(t, endPassword, nil)
	host, port := splitAddr(t, tg.Addr)
	stream := endTarget{addr: tg.Addr, session: sshSession(func(s *gateway.Session) { s.Target = tg.EchoAddr })}
	for name, taken := range map[string]endTarget{"a stream": stream, "a remote forward": sshRemoteForward(t)} {
		t.Run(name, func(t *testing.T) {
			run := func(target endTarget) (*front, *gateway.EndGateway, <-chan error) {
				g := gateway.NewEndGateway(t, false, (&net.Dialer{}).DialContext)
				f := newFront(t)
				done := g.Run(t.Context(), t, realConnectors["ssh"], func(s *gateway.Session) {
					f.as(s, gateway.KindStream)
					target.session(s, host, port)
				})
				if target.greet != nil {
					target.greet(t, f)
				}
				return f, g, done
			}
			other, og, served := run(stream)
			_, g, done := run(taken)
			g.Terminate()
			<-done
			send(t, other, []byte("ping"))
			got := make([]byte, 4)
			_, err := io.ReadFull(other.user, got)
			require.NoError(t, err)
			require.Equal(t, "ping", string(got))
			require.NoError(t, other.user.Close())
			require.NoError(t, <-served)
			for want, g := range map[string]*gateway.EndGateway{"terminated": g, "closed": og} {
				require.Eventually(t, func() bool { return slices.Equal(g.Ended(), []string{want}) }, 5*time.Second, time.Millisecond)
			}
		})
	}
}
