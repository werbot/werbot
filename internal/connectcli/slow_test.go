package connectcli

import (
	"bytes"
	"io"
	"math/rand/v2"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"
)

// closedChannel is a channel that the gateway has closed after its output.
type closedChannel struct {
	gossh.Channel
	output io.Reader
}

func (c closedChannel) Read(p []byte) (int, error) { return c.output.Read(p) }
func (closedChannel) Write([]byte) (int, error)    { return 0, io.EOF }
func (closedChannel) Stderr() io.ReadWriter        { return &bytes.Buffer{} }
func (closedChannel) CloseWrite() error            { return nil }
func (closedChannel) Close() error                 { return nil }

// closing is a connection to the gateway that opens ch.
type closing struct {
	gossh.Conn
	ch closedChannel
}

func (c closing) OpenChannel(string, []byte) (gossh.Channel, <-chan *gossh.Request, error) {
	reqs := make(chan *gossh.Request)
	close(reqs)
	return c.ch, reqs, nil
}

// slowProgram is the connection of a program that is there: it takes 256 KiB of
// output a second and sends a byte every second.
type slowProgram struct {
	net.Conn
	got    bytes.Buffer
	closed atomic.Bool
}

func (p *slowProgram) Read(b []byte) (int, error) {
	time.Sleep(time.Second)
	if p.closed.Load() {
		return 0, net.ErrClosed
	}
	return copy(b, "x"), nil
}

func (p *slowProgram) Write(b []byte) (int, error) {
	time.Sleep(time.Duration(len(b)) * time.Second / (256 << 10))
	if p.closed.Load() {
		return 0, net.ErrClosed
	}
	return p.got.Write(b)
}
func (p *slowProgram) Close() error       { p.closed.Store(true); return nil }
func (*slowProgram) RemoteAddr() net.Addr { return &net.TCPAddr{} }

// A program that is there gets all output of a channel that is closed, however
// long it takes, also when it still sends.
func TestConnectSlowProgram(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		answer := make([]byte, 4<<20) // 16 s
		_, _ = rand.NewChaCha8([32]byte{1}).Read(answer)
		p := &slowProgram{}
		gw := &gossh.Client{Conn: closing{ch: closedChannel{output: bytes.NewReader(answer)}}}
		b := &binding{link: newLink(gw, Endpoint{}, nil, "pg", io.Discard), stderr: io.Discard}
		b.forward(t.Context(), p)
		require.True(t, bytes.Equal(answer, p.got.Bytes()), "%d bytes of %d", p.got.Len(), len(answer))
	})
}
