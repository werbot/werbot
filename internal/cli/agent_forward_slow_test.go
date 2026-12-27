package cli

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"net"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connectcli"
)

// slowProgram is the connection of a program that is there: it takes 256 KiB of output
// a second and sends a byte every second, or only one and then ends its input.
type slowProgram struct {
	net.Conn
	once   bool
	sent   int // read by the forwarder; read by the test after it
	got    bytes.Buffer
	closed atomic.Bool
}

func (p *slowProgram) Read(b []byte) (int, error) {
	if p.once && p.sent > 0 {
		return 0, io.EOF
	}
	time.Sleep(time.Second)
	if p.closed.Load() {
		return 0, net.ErrClosed
	}
	p.sent++
	return copy(b, "x"), nil
}

func (p *slowProgram) Write(b []byte) (int, error) {
	time.Sleep(time.Duration(len(b)) * time.Second / (256 << 10))
	if p.closed.Load() {
		return 0, net.ErrClosed
	}
	return p.got.Write(b)
}
func (p *slowProgram) Close() error { p.closed.Store(true); return nil }

// endedGateway is a connection that the gateway has closed after output.
type endedGateway struct {
	net.Conn
	output io.Reader
	closed atomic.Bool
}

func (g *endedGateway) Read(b []byte) (int, error) {
	if g.closed.Load() {
		return 0, net.ErrClosed
	}
	return g.output.Read(b)
}
func (*endedGateway) Write([]byte) (int, error) { return 0, syscall.EPIPE }
func (g *endedGateway) Close() error            { g.closed.Store(true); return nil }

// A program that is there gets all that a gateway connection brought before its end,
// however long it takes, also when it still sends or has ended its input since. What it
// sends is read: input that waits at the close would reset its connection.
func TestAgentForwarderSlowProgram(t *testing.T) {
	for name, once := range map[string]bool{"it still sends": false, "it sends once": true} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				output, errOut := make([]byte, 4<<20), &lockedBuffer{} // 16 s
				_, _ = rand.NewChaCha8([32]byte{1}).Read(output)
				f, err := startForwarder(t.Context(), nil, func(context.Context, connectcli.Endpoint) (net.Conn, error) {
					return &endedGateway{output: bytes.NewReader(output)}, nil
				}, errOut)
				require.NoError(t, err)
				defer f.Close()
				p := &slowProgram{once: once}
				f.forward(t.Context(), p, connectcli.Endpoint{})
				require.True(t, bytes.Equal(output, p.got.Bytes()), "%d bytes of %d", p.got.Len(), len(output))
				require.Empty(t, errOut.String())
				if !once {
					require.Greater(t, p.sent, 10)
				}
			})
		})
	}
}
