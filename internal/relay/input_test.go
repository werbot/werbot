package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// terminalOn opens a web terminal whose gateway stream runs over the replica
// bridge and, with reports, says that it reports the input.
func terminalOn(t *testing.T, bridge int, reports bool) (*cluster, *h2Gateway, *websocket.Conn, *framePipe) {
	t.Helper()
	c := newCluster(t, 2, func(_ int, r *Relay) { r.cfg.WebURL, r.ping = webURL, noPing })
	g := startH2Gateway(t, c, c.rs[bridge])
	ws := openers["terminal"](t, c.rs[0])
	gw := g.stream(t)
	if reports {
		gw.sendTaken(0)
		typ, msg := recv(t, ws)
		require.Equal(t, websocket.MessageText, typ)
		require.JSONEq(t, `{"type":"taken","bytes":0}`, msg)
	}
	return c, g, ws, gw
}

// arrived reads gw into a channel, one item for each frame.
func arrived(gw Pipe) <-chan []byte {
	out := make(chan []byte, 1024)
	go func() {
		defer close(out)
		for {
			d, _, _, _, err := gw.Read()
			if err != nil {
				return
			}
			out <- bytes.Clone(d)
		}
	}()
	return out
}

// quiet collects what comes on ch until nothing came for a second.
func quiet(ch <-chan []byte) (all []byte) {
	for {
		select {
		case d := <-ch:
			all = append(all, d...)
		case <-time.After(time.Second):
			return all
		}
	}
}

// While the session takes no input its output goes on, also to a client that
// does not know the reports and sends on. Once that client left, the waiting
// Write ends and the slots are free.
func TestUntakenInputKeepsOutput(t *testing.T) {
	t.Parallel()
	const size = 10 << 20
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			c, g, ws, gw := terminalOn(t, bridge, true)
			ws.SetReadLimit(1 << 20)
			stalled(t, flood(toWS(ws)))

			go func() { _ = gw.Write(make([]byte, size)) }()
			ctx, cancel := context.WithTimeout(t.Context(), fillTime)
			defer cancel()
			for got := 0; got < size; {
				typ, b, err := ws.Read(ctx)
				require.NoError(t, err, "after %d bytes", got)
				if typ == websocket.MessageBinary {
					got += len(b)
				}
			}
			require.EqualValues(t, 1, streams(t, c.rs[0]), "the terminal is open")

			require.NoError(t, ws.CloseNow())
			streamsAre(t, c.rs[0], 0, released, "the slot is free")
			require.NoError(t, take(t, g.results), "the gateway's stream ends")
			streamsAre(t, c.rs[bridge], 0, released, "the slot of the bridge is free")
		})
	}
}

// A client that sends on and takes no output keeps nothing at the server once its
// stream is over: toBrowser waits for the client then and reads no more.
func TestUntakenOutputEndsWaitingInput(t *testing.T) {
	t.Parallel()
	for name, gone := range map[string]bool{"unanswered ping": false, "gateway gone": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c := newCluster(t, 1, func(_ int, r *Relay) { r.ping = 3 * time.Second })
			g := startH2Gateway(t, c, c.rs[0])
			returned := make(chan struct{})
			ws := clientOf(t, c.rs[0], "terminal", func(srv *httptest.Server) {
				h := srv.Config.Handler
				srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.ServeHTTP(w, r); close(returned) })
			})
			gw := g.stream(t)
			gw.sendTaken(0)
			out, in := flood(gw.Write), flood(toWS(ws))
			if gone {
				stalled(t, out, in)
				g.cut()
			}
			streamsAre(t, c.rs[0], 0, fillTime, "the slot is free")
			select {
			case <-returned:
			case <-time.After(2*c.rs[0].ping + released):
				t.Fatal("the handler still holds the connection")
			}
		})
	}
}

// The input stops at inputLimit, a report lets as much more through, and all of
// it arrives in order.
func TestInputWaitsForReports(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			_, _, ws, gw := terminalOn(t, bridge, true)
			want := make([]byte, 1<<20)
			_, _ = rand.Read(want)
			go func() {
				for part := range slices.Chunk(want, pipeFrameBytes) {
					if toWS(ws)(part) != nil {
						return
					}
				}
			}()
			in := arrived(gw)
			got := quiet(in)
			assert.Len(t, got, inputLimit)
			gw.sendTaken(2 * pipeFrameBytes)
			got = append(got, quiet(in)...)
			assert.Len(t, got, inputLimit+2*pipeFrameBytes)
			typ, msg := recv(t, ws)
			for typ == websocket.MessageBinary { // probes of the waiting client
				require.Empty(t, msg)
				typ, msg = recv(t, ws)
			}
			assert.JSONEq(t, `{"type":"taken","bytes":65536}`, msg, "the page hears of it")
			for len(got) < len(want) {
				gw.sendTaken(4 * pipeFrameBytes)
				more := quiet(in)
				require.NotEmpty(t, more)
				got = append(got, more...)
			}
			assert.True(t, bytes.Equal(want, got), "all input, in order")
		})
	}
}

// What the page sends past its own 256 KiB, a Ctrl+C behind the end of a paste,
// does not wait at the server.
func TestInputLimitLeavesRoom(t *testing.T) {
	t.Parallel()
	for layout, bridge := range layouts {
		t.Run(layout, func(t *testing.T) {
			t.Parallel()
			_, _, ws, gw := terminalOn(t, bridge, true)
			for range 8 {
				require.NoError(t, toWS(ws)(make([]byte, 32<<10)))
			}
			for range 100 { // pressed again and again
				require.NoError(t, toWS(ws)([]byte("\x1b[201~\x03")))
			}
			got := quiet(arrived(gw))
			assert.Len(t, got, 256<<10+700)
			assert.True(t, bytes.HasSuffix(got, []byte("\x1b[201~\x03")))
		})
	}
}

// A Write that waits for a report ends with the stream.
func TestWaitingInputEndsWithStream(t *testing.T) {
	t.Parallel()
	gw, peer := memPair()
	p := &inputPipe{Pipe: gw, reports: true, out: inputLimit, more: make(chan struct{}, 1), ended: make(chan struct{})}
	written := make(chan error, 1)
	go func() { written <- p.Write([]byte("x")) }()
	require.NoError(t, peer.Close(ReasonClosed))
	assert.Equal(t, ReasonClosed, closeReason(p))
	assert.ErrorIs(t, take(t, written), errPipeClosed)
}

// Without the first report nothing waits: a gateway that sends none gets all
// input at once. An SSH client has no limit and gets no text either.
func TestInputWithoutReports(t *testing.T) {
	t.Parallel()
	const size = 1 << 20
	sends := func(t *testing.T, ws *websocket.Conn, gw Pipe) {
		t.Helper()
		for range size / pipeFrameBytes {
			require.NoError(t, toWS(ws)(make([]byte, pipeFrameBytes)))
		}
		assert.Len(t, quiet(arrived(gw)), size)
	}
	t.Run("terminal", func(t *testing.T) {
		t.Parallel()
		_, _, ws, gw := terminalOn(t, 0, false)
		sends(t, ws, gw)
	})
	t.Run("ssh", func(t *testing.T) {
		t.Parallel()
		c := newCluster(t, 1, func(_ int, r *Relay) { r.ping = noPing })
		g := startH2Gateway(t, c, c.rs[0])
		ws := openers["ssh"](t, c.rs[0])
		gw := g.stream(t)
		gw.sendTaken(0)
		sends(t, ws, gw)
		require.NoError(t, gw.Write([]byte("out")))
		typ, got := recv(t, ws)
		assert.Equal(t, [2]any{websocket.MessageBinary, "out"}, [2]any{typ, got})
	})
}
