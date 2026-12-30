package kubeproxy_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/websocket"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// channel gives messages of one channel of a WebSocket.
type channel struct {
	ws *websocket.Conn
	ch byte
}

func (c channel) Write(p []byte) (int, error) {
	_, err := c.ws.Write(append([]byte{c.ch}, p...))
	return len(p), err
}

// terminal is a client over a WebSocket of version, with an input and a terminal.
func terminal(t *testing.T, h *half, version string) (*websocket.Conn, *rawClient) {
	t.Helper()
	g := h.dial(t)
	cfg, err := websocket.NewConfig("ws://"+h.addr+execPath+"?stdin=1&stdout=1&tty=1&stderr=1&command=x", "http://"+h.addr)
	require.NoError(t, err)
	cfg.Protocol = []string{version}
	ws, err := websocket.NewClient(cfg, g)
	require.NoError(t, err)
	ws.PayloadType = websocket.BinaryFrame
	in := channel{ws, 0}
	return ws, &rawClient{conn: g, out: &wsOutput{ws: ws}, write: func(p []byte) error { _, err := in.Write(p); return err }}
}

// Of sizes that come faster than resizePace the last one counts; the input behind
// them does not wait.
func TestResizePaced(t *testing.T) {
	const events = 2000
	got := make(chan []kubeproxy.TerminalSize, 1)
	h := newHalf(t, func(_ context.Context, c *kubetest.Command) error {
		if c.Stderr != nil {
			return io.ErrUnexpectedEOF // a terminal has one output
		}
		go echo(c, 5)
		var sizes []kubeproxy.TerminalSize
		for s := range c.Resize {
			if sizes = append(sizes, s); s.Width == events {
				break
			}
		}
		got <- sizes
		return nil
	})
	ws, c := terminal(t, h, "v5.channel.k8s.io")
	begun := time.Now()
	for enc, i := json.NewEncoder(channel{ws, 4}), 1; i <= events; i++ {
		require.NoError(t, enc.Encode(kubeproxy.TerminalSize{Width: uint16(i), Height: 1}))
	}
	c.requireEcho(t)
	require.Less(t, time.Since(begun), 5*time.Second)
	sizes := <-got
	require.LessOrEqual(t, len(sizes), int(time.Since(begun)/(100*time.Millisecond))+2)
	require.EqualValues(t, events, sizes[len(sizes)-1].Width)
	require.NoError(t, c.conn.Close())
	h.requireEnded(t, 3*time.Second)
}

// A size nobody can read, or one that never ends, ends the sizes and not the
// command.
func TestResizeMalformed(t *testing.T) {
	for name, text := range map[string]string{"no JSON": "120x40", "too big a number": `{"Width":70000}`, "endless": `{"Width":1,"x":"` + strings.Repeat("x", 1<<20)} {
		t.Run(name, func(t *testing.T) {
			got := make(chan int, 1)
			h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
				n := 0
				for range c.Resize {
					n++
				}
				got <- n
				echo(c, 5)
				<-ctx.Done()
				return nil
			})
			ws, c := terminal(t, h, "v5.channel.k8s.io")
			for i, m := range []string{`{"Width":80,"Height":24}`, text, `{"Width":120,"Height":40}`} {
				if i == 2 && name == "endless" {
					break // it would end the text
				}
				_, err := channel{ws, 4}.Write([]byte(m))
				require.NoError(t, err)
			}
			require.Equal(t, 1, <-got)
			c.requireEcho(t)
			require.NoError(t, c.conn.Close())
			h.requireEnded(t, 3*time.Second)
		})
	}
}

// The signal of version 5 ends the input; in version 4 its message is of a channel
// that does not exist.
func TestCloseSignal(t *testing.T) {
	for version, ends := range map[string]bool{"v5.channel.k8s.io": true, "v4.channel.k8s.io": false} {
		t.Run(version, func(t *testing.T) {
			input := make(chan error, 1)
			h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
				echo(c, 5)
				_, err := c.Stdin.Read(make([]byte, 1))
				input <- err
				<-ctx.Done()
				return nil
			})
			ws, c := terminal(t, h, version)
			c.requireEcho(t)
			for _, other := range [][]byte{{}, {9, 1}, {255}, {255, 9}} { // nothing of these is an input or its end
				_, err := ws.Write(other)
				require.NoError(t, err)
			}
			select {
			case <-input:
				t.Fatal("the input ended early")
			case <-time.After(100 * time.Millisecond):
			}
			_, err := ws.Write([]byte{255, 0})
			require.NoError(t, err)
			if ends {
				require.ErrorIs(t, <-input, io.EOF)
				require.NoError(t, c.conn.Close())
			} else {
				require.NoError(t, c.write([]byte("x")))
				require.NoError(t, <-input)
				require.NoError(t, c.conn.Close())
			}
			h.requireEnded(t, 3*time.Second)
		})
	}
}

// Only the first fragment of a message names its channel: the gateway takes whole
// ones only, and says so.
func TestWebSocketFragmentsRefused(t *testing.T) {
	input := make(chan error, 1)
	h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
		echo(c, 5)
		_, err := io.Copy(io.Discard, c.Stdin)
		input <- err
		<-ctx.Done()
		return nil
	})
	_, c := terminal(t, h, "v5.channel.k8s.io")
	c.requireEcho(t) // positive control: whole messages pass
	_, err := c.conn.Write([]byte{
		0x02, 0x83, 0, 0, 0, 0, 0, 'h', 'i', // the first fragment, for the input
		0x80, 0x82, 0, 0, 0, 0, 255, 0, // the last, which would name the end of the input
	})
	require.NoError(t, err)
	require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	b, err := io.ReadAll(c.conn)
	require.NoError(t, err)
	require.True(t, bytes.HasSuffix(b, []byte{0x88, 2, 1003 >> 8, 1003 & 0xff}), "closed with status 1003")
	h.requireEnded(t, 3*time.Second)
	err = wait(t, input, time.Second)
	require.Error(t, err)
	require.NotErrorIs(t, err, io.EOF, "the input was cut, it did not end")
}

// The first message of the gateway is empty: a client learns that the command
// begins. It comes on the first output the command has.
func TestFirstMessageEmpty(t *testing.T) {
	h := newHalf(t, func(ctx context.Context, _ *kubetest.Command) error { <-ctx.Done(); return nil })
	ws, c := terminal(t, h, "v5.channel.k8s.io")
	require.NoError(t, c.conn.SetReadDeadline(time.Now().Add(5*time.Second)))
	var m []byte
	require.NoError(t, websocket.Message.Receive(ws, &m))
	require.Equal(t, []byte{1}, m)
	require.NoError(t, c.conn.Close())
	h.requireEnded(t, 3*time.Second)
}
