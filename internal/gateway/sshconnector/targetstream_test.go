package sshconnector

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
	"github.com/werbot/werbot/internal/gateway/sshtest"
)

// finished is a client that has sent all of its input and is there.
type finished struct {
	io.Reader
	got bytes.Buffer
}

func (f *finished) Write(p []byte) (int, error) { return f.got.Write(p) }
func (*finished) Close() error                  { return nil }

// lost is the client of finished that has left.
type lost struct{ *finished }

func (lost) Write([]byte) (int, error) { return 0, io.EOF }

// pipeConn is a connection to a target in fake time that knows what its close does
// with unsent data.
type pipeConn struct {
	net.Conn
	linger atomic.Int64
}

func (c *pipeConn) SetLinger(sec int) error { c.linger.Store(int64(sec)); return nil }

const drops, sends = 0, -1

// streamTo is a session with the input of client; program is the far side of its
// stream. drop loses conn, the connection to the target.
func streamTo(t *testing.T, client io.ReadWriteCloser, program func(gossh.Channel)) (s *gateway.Session, conn *pipeConn, drop func()) {
	near, far := net.Pipe()
	conn = &pipeConn{Conn: near}
	s = newSession(t, &sshtest.Target{Addr: "10.0.0.5:22", Password: "pw"}, gateway.KindStream)
	s.Stream, s.Target = client, "10.0.0.5:80"
	s.Dial = func(context.Context, string, string) (net.Conn, error) {
		go sshtest.ServeStream(t, far, program)
		return conn, nil
	}
	return s, conn, func() { _ = far.Close() }
}

// takes reads ch to its end at rate bytes a second.
func takes(ch gossh.Channel, rate int) (got []byte) {
	for b := make([]byte, 16<<10); ; {
		n, err := ch.Read(b)
		got = append(got, b[:n]...)
		if err != nil {
			return got
		}
		time.Sleep(time.Duration(n) * time.Second / time.Duration(rate))
	}
}

// A target that has ended its output, before the client or with it, gets all
// input in its own time.
func TestStreamInputAfterBothEnds(t *testing.T) {
	const rate = 64 << 10 // the window takes 32 s
	input := connectortest.LongAnswer()
	for name, output := range map[string][]byte{"target ends first": nil, "both at once": connectortest.LongAnswer()} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var got []byte
				client := &finished{Reader: bytes.NewReader(input)}
				s, conn, _ := streamTo(t, client, func(ch gossh.Channel) {
					go func() { _, _ = ch.Write(output); _ = ch.CloseWrite() }()
					got = takes(ch, rate)
					_ = ch.Close()
				})
				require.NoError(t, <-serve(t.Context(), s))
				synctest.Wait()
				require.True(t, bytes.Equal(input, got), "the target got %d bytes of %d", len(got), len(input))
				require.True(t, bytes.Equal(output, client.got.Bytes()), "the client got %d bytes of %d", client.got.Len(), len(output))
				require.EqualValues(t, sends, conn.linger.Load())
			})
		})
	}
}

// Input that the target does not take holds the session for a minute and is an error
// that names the resource and the bytes, never the input.
func TestStreamInputNotTaken(t *testing.T) {
	const secret = "the-input-of-the-user "
	for name, c := range map[string]struct {
		size int
		left string
	}{
		"more than the window": {3 << 20, "3145728 bytes sent, at most 2097152 of them left"},
		"less than the window": {len(secret), "22 bytes sent, at most 22 of them left"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				input := bytes.Repeat([]byte(secret), c.size/len(secret)+1)[:c.size]
				s, conn, _ := streamTo(t, &finished{Reader: bytes.NewReader(input)}, func(ch gossh.Channel) {
					_ = ch.CloseWrite()
					// room for all of it: the server grants a window in steps
					_, _ = io.CopyN(io.Discard, ch, max(0, int64(c.size)-(2<<20)+(128<<10))) // and stops
				})
				start := time.Now()
				err := <-serve(t.Context(), s)
				require.ErrorContains(t, err, "did not take all input within 1m0s: "+c.left)
				assert.Contains(t, err.Error(), "resource target ("+s.Resource.ID.String()+")")
				assert.NotContains(t, err.Error(), "user")
				assert.Equal(t, time.Minute, time.Since(start))
				assert.EqualValues(t, drops, conn.linger.Load())
			})
		})
	}
}

// A connection that is lost while its target takes the input is an error too.
func TestStreamConnectionLostWhileTaking(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, drop := streamTo(t, &finished{Reader: bytes.NewReader([]byte("input"))}, func(ch gossh.Channel) { _ = ch.CloseWrite() })
		time.AfterFunc(20*time.Second, drop)
		start := time.Now()
		require.ErrorContains(t, <-serve(t.Context(), s), "did not take all input before its connection ended: 5 bytes sent")
		require.Equal(t, 20*time.Second, time.Since(start))
	})
}

// A stream does not wait for the target without input, nor for a client that has left.
func TestStreamEndsWithoutWait(t *testing.T) {
	for name, client := range map[string]io.ReadWriteCloser{
		"no input":        &finished{Reader: bytes.NewReader(nil)},
		"the client left": lost{&finished{Reader: bytes.NewReader([]byte("input"))}},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				s, conn, _ := streamTo(t, client, func(ch gossh.Channel) {
					_, _ = io.WriteString(ch, "output")
					_ = ch.CloseWrite()
				})
				start := time.Now()
				require.NoError(t, <-serve(t.Context(), s))
				require.Zero(t, time.Since(start))
				require.EqualValues(t, sends, conn.linger.Load(), "input on its way still arrives")
			})
		})
	}
}

// fullConn is a connection to a target that calls full once it takes no more data.
type fullConn struct {
	*net.TCPConn
	full func()
}

func (c fullConn) Write(p []byte) (int, error) {
	defer time.AfterFunc(time.Second, c.full).Stop()
	return c.TCPConn.Write(p)
}

// haltedConn is a connection that its SSH server does not read any more once
// halt is closed, until gone is.
type haltedConn struct {
	net.Conn
	halt, gone chan struct{}
}

func (c haltedConn) Read(p []byte) (int, error) {
	select {
	case <-c.halt:
		<-c.gone
		return 0, net.ErrClosed
	default:
		return c.Conn.Read(p)
	}
}

// A stream that is cut sends nothing more: what its connection still holds is dropped.
func TestStreamCutDropsUnsent(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	s := newSession(t, &sshtest.Target{Addr: ln.Addr().String(), Password: "pw"}, gateway.KindStream)
	s.Stream, s.Target = &finished{Reader: connectortest.Endless{}}, "10.0.0.5:80"
	full := make(chan struct{})
	s.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err != nil {
			return nil, err
		}
		_ = c.(*net.TCPConn).SetWriteBuffer(32 << 10) // far less than the window
		return fullConn{c.(*net.TCPConn), sync.OnceFunc(func() { close(full) })}, nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	served := serve(ctx, s)
	far, err := ln.Accept()
	require.NoError(t, err)
	_ = far.(*net.TCPConn).SetReadBuffer(32 << 10)
	h := haltedConn{far, make(chan struct{}), make(chan struct{})}
	defer close(h.gone)
	go sshtest.ServeStream(t, h, func(gossh.Channel) { close(h.halt) })
	select {
	case <-full:
	case <-time.After(2 * waitFor):
		t.Fatal("the connection never filled")
	}
	cancel()
	require.NoError(t, wait(t, served))
	require.NoError(t, far.SetReadDeadline(time.Now().Add(waitFor)))
	_, err = io.Copy(io.Discard, far)
	require.ErrorIs(t, err, syscall.ECONNRESET, "the target got all that the connection held")
}
