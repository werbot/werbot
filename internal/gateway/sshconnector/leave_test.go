package sshconnector

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// gone is the channel of a client that has left: it takes no output, and the
// input that it sent before goes on.
type gone struct{ io.Reader }

func (gone) Write([]byte) (int, error) { return 0, io.EOF }
func (gone) Close() error              { return nil }

// deaf is a channel to a target that sends and takes no input. As with sshd, a
// waiting write goes on after Close, until the connection ends.
type deaf struct {
	connectortest.Endless
	conn  chan struct{}
	stuck bool // the connection takes no data at all, so Close waits too
}

func (d deaf) Write([]byte) (int, error) { <-d.conn; return 0, io.EOF }
func (d deaf) Close() error {
	if d.stuck {
		<-d.conn
	}
	return nil
}

// A stream ends soon after its client left, also when the target takes no input.
func TestPipeClientLeaves(t *testing.T) {
	for name, stuck := range map[string]bool{"program": false, "connection": true} {
		t.Run(name+" takes nothing", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start, conn := time.Now(), make(chan struct{})
				closeConn := sync.OnceFunc(func() { close(conn) })
				require.NoError(t, pipe(gone{connectortest.Endless{}}, deaf{conn: conn, stuck: stuck}, closeConn, gateway.Secret{}))
				require.Equal(t, 5*time.Second, time.Since(start))
			})
		})
	}
}

// slow is a target that sends and takes 256 KiB of input a second.
type slow struct {
	connectortest.Endless
	closed chan struct{}
	once   sync.Once
	got    int
}

func (s *slow) Write(p []byte) (int, error) {
	select {
	case <-s.closed:
		return 0, net.ErrClosed
	case <-time.After(time.Duration(len(p)) * time.Second / (256 << 10)):
		s.got += len(p)
		return len(p), nil
	}
}
func (s *slow) Close() error { s.once.Do(func() { close(s.closed) }); return nil }

// Input that the target still takes arrives after its client has left.
func TestPipeInputAfterLeaving(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const size = 1 << 20 // 4 s
		target := &slow{closed: make(chan struct{})}
		require.NoError(t, pipe(gone{io.LimitReader(connectortest.Endless{}, size)}, target, func() {}, gateway.Secret{}))
		require.Equal(t, size, target.got)
	})
}

// ended is a channel that the target has closed after its output.
type ended struct{ io.Reader }

func (ended) Write([]byte) (int, error) { return 0, io.EOF }
func (ended) Close() error              { return nil }

// A client that is there gets all output of a target that has closed, however
// long it takes, also when it still sends.
func TestPipeTargetEnds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, answer := connectortest.NewSlowClient(), connectortest.LongAnswer()
		require.NoError(t, pipe(client, ended{bytes.NewReader(answer)}, func() {}, gateway.Secret{}))
		require.True(t, bytes.Equal(answer, client.Got.Bytes()), "%d bytes of %d", client.Got.Len(), len(answer))
	})
}

// duplex is one end of a stream with half-close.
type duplex struct {
	in  *io.PipeReader
	out *io.PipeWriter
}

func newDuplex() (a, b duplex) {
	ar, bw := io.Pipe()
	br, aw := io.Pipe()
	return duplex{ar, aw}, duplex{br, bw}
}

func (d duplex) Read(p []byte) (int, error)  { return d.in.Read(p) }
func (d duplex) Write(p []byte) (int, error) { return d.out.Write(p) }
func (d duplex) CloseWrite() error           { return d.out.Close() }
func (d duplex) Close() error                { _ = d.in.Close(); return d.out.Close() }

// A side that has ended its direction gets everything that the other one still
// sends, however late it begins and however long it takes.
func TestPipeHalfClose(t *testing.T) {
	for _, first := range []string{"client", "target"} {
		t.Run(first+" ends first", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				asks, client := newDuplex()
				answers, target := newDuplex()
				if first == "target" {
					asks, answers = answers, asks
				}
				piped := make(chan error, 1)
				go func() { piped <- pipe(client, target, func() {}, gateway.Secret{}) }()
				go func() {
					_, _ = io.WriteString(asks, "ask")
					_ = asks.CloseWrite()
				}()
				asked := make(chan string, 1)
				const parts, part = 60, 1000
				go func() {
					got, _ := io.ReadAll(answers)
					asked <- string(got)
					for range parts {
						time.Sleep(10 * time.Second)
						_, _ = answers.Write(make([]byte, part))
					}
					_ = answers.CloseWrite()
				}()
				got, err := io.ReadAll(asks)
				require.NoError(t, err)
				require.Len(t, got, parts*part)
				require.Equal(t, "ask", <-asked)
				require.NoError(t, <-piped)
			})
		})
	}
}

// A connection of a remote forward ends soon after its client left, and at once
// when the session does.
func TestRemoteForwardClientLeaves(t *testing.T) {
	for name, ends := range map[string]time.Duration{"alone": leaveDrain, "with the session": leaveDrain / 2} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				far, conn := net.Pipe()
				go func() { _, _ = io.WriteString(far, "line\n") }() // and takes no input
				rf := &gateway.RemoteForward{Open: func(string, uint32) (io.ReadWriteCloser, error) { return gone{connectortest.Endless{}}, nil }}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				if ends < leaveDrain {
					time.AfterFunc(ends, cancel)
				}
				start := time.Now()
				forwardConn(ctx, conn, rf, gateway.Secret{})
				require.Equal(t, ends, time.Since(start))
				_, err := far.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF, "the connection at the target is open")
			})
		})
	}
}

// muteConn is a connection to a target from which nothing arrives any more once
// mute is closed, also no answer to the close of a channel.
type muteConn struct {
	net.Conn
	mute, closed chan struct{}
	once         sync.Once
}

func (c *muteConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	select {
	case <-c.mute:
		<-c.closed
		return 0, net.ErrClosed
	default:
		return n, err
	}
}
func (c *muteConn) Close() error { c.once.Do(func() { close(c.closed) }); return c.Conn.Close() }

// leaver leaves with the first output that it gets.
type leaver struct {
	gone
	leave func()
}

func (l leaver) Write(p []byte) (int, error) { l.leave(); return l.gone.Write(p) }

// Over SSH a session ends soon after its client left, also when the target never
// answers the close of the channel.
func TestForwardClientLeaves(t *testing.T) {
	tg := sshtest.StartTarget(t, "pw", nil)
	s := newSession(t, tg, gateway.KindStream)
	conn := &muteConn{mute: make(chan struct{}), closed: make(chan struct{})}
	s.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		var err error
		conn.Conn, err = (&net.Dialer{}).DialContext(ctx, network, addr)
		return conn, err
	}
	s.Target = tg.EchoAddr
	s.Stream = leaver{gone{connectortest.Endless{}}, sync.OnceFunc(func() { close(conn.mute) })}
	served := serve(t.Context(), s)
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(leaveDrain + 3*time.Second):
		_ = conn.Close()
		<-served
		t.Fatal("the session goes on")
	}
	select {
	case <-conn.mute:
	default:
		t.Fatal("the client never left")
	}
}
