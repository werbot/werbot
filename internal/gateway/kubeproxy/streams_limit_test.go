package kubeproxy_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/kubeproxy"
	"github.com/werbot/werbot/internal/gateway/kubeproxy/kubetest"
)

// asExec makes r ask for an exec over the protocol of headers.
func asExec(method string, headers ...string) *http.Request {
	r := httptest.NewRequest(method, "http://prod.apps.test"+execPath+"?stdout=1&command=x", nil)
	for _, h := range headers {
		name, value, _ := strings.Cut(h, ": ")
		r.Header.Add(name, value)
	}
	return r
}

var wsHeaders = []string{"Connection: keep-alive, Upgrade", "Upgrade: websocket", "Sec-WebSocket-Version: 13", "Sec-WebSocket-Key: AAAAAAAAAAAAAAAAAAAAAA==",
	"Sec-WebSocket-Protocol: base64url.bearer.authorization.k8s.io.x, v5.channel.k8s.io"}

// What is not one of the three protocols is refused before the connection is
// taken: the caller can still answer.
func TestAcceptStreamsRefuses(t *testing.T) {
	without := func(all []string, name string, more ...string) []string {
		var out []string
		for _, h := range all {
			if !strings.HasPrefix(h, name+":") {
				out = append(out, h)
			}
		}
		return append(out, more...)
	}
	body := asExec(http.MethodPost, spdyHeaders...)
	body.ContentLength = 4
	for name, c := range map[string]struct {
		r     *http.Request
		takes bool // positive control: it goes on to take the connection
	}{
		"WebSocket":          {asExec(http.MethodGet, wsHeaders...), true},
		"WebSocket v4":       {asExec(http.MethodGet, without(wsHeaders, "Sec-WebSocket-Protocol", "Sec-WebSocket-Protocol: v4.channel.k8s.io")...), true},
		"own origin":         {asExec(http.MethodGet, append(wsHeaders, "Origin: https://prod.apps.test")...), true},
		"SPDY":               {asExec(http.MethodPost, spdyHeaders...), true},
		"SPDY, many":         {asExec(http.MethodPost, append(spdyHeaders, "X-Stream-Protocol-Version: v5.channel.k8s.io")...), true},
		"no upgrade":         {asExec(http.MethodGet), false},
		"no Connection":      {asExec(http.MethodGet, without(wsHeaders, "Connection")...), false},
		"another protocol":   {asExec(http.MethodGet, "Connection: Upgrade", "Upgrade: h2c"), false},
		"WebSocket by POST":  {asExec(http.MethodPost, wsHeaders...), false},
		"WebSocket version":  {asExec(http.MethodGet, without(wsHeaders, "Sec-WebSocket-Version", "Sec-WebSocket-Version: 8")...), false},
		"WebSocket key":      {asExec(http.MethodGet, without(wsHeaders, "Sec-WebSocket-Key")...), false},
		"foreign origin":     {asExec(http.MethodGet, append(wsHeaders, "Origin: https://other.example.test")...), false},
		"no subprotocol":     {asExec(http.MethodGet, without(wsHeaders, "Sec-WebSocket-Protocol")...), false},
		"old subprotocol":    {asExec(http.MethodGet, without(wsHeaders, "Sec-WebSocket-Protocol", "Sec-WebSocket-Protocol: channel.k8s.io")...), false},
		"SPDY, no version":   {asExec(http.MethodPost, spdyHeaders[:2]...), false},
		"SPDY, v5 only":      {asExec(http.MethodPost, append(spdyHeaders[:2:2], "X-Stream-Protocol-Version: v5.channel.k8s.io")...), false},
		"SPDY with a body":   {body, false},
		"SPDY and WebSocket": {asExec(http.MethodPost, append(spdyHeaders, "Upgrade: websocket")...), false},
	} {
		w := &noHijack{ResponseRecorder: httptest.NewRecorder()}
		s, ctx, err := kubeproxy.AcceptStreams(w, c.r, kubeproxy.StreamOptions{Stdout: true})
		var refused *kubeproxy.StatusError
		require.ErrorAs(t, err, &refused, name)
		require.Equal(t, http.StatusBadRequest, refused.Code)
		require.Nil(t, s)
		require.Nil(t, ctx)
		require.Equal(t, c.takes, w.asked, name)
		require.False(t, w.Flushed || w.Body.Len() > 0 || len(w.Header()) > 0, "nothing is written")
	}
}

// noHijack is a writer whose connection cannot be taken, as over HTTP/2.
type noHijack struct {
	*httptest.ResponseRecorder
	asked bool
}

func (w *noHijack) SetWriteDeadline(time.Time) error { return http.ErrNotSupported }
func (w *noHijack) Unwrap() http.ResponseWriter      { w.asked = true; return nil2{} }

// nil2 ends the chain of an http.ResponseController.
type nil2 struct{ http.ResponseWriter }

// frame is a SPDY frame that begins with head and announces length bytes, of which
// it has those of payload.
func frame(head, length uint32, payload ...byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, head)
	return append(binary.BigEndian.AppendUint32(b, length), payload...)
}

const spdyControl = 0x80030000

// Only frames of a kubectl pass, and none that is long: the gateway keeps many of
// them while a command does not read.
func TestSPDYFramesBounded(t *testing.T) {
	const stdout, longest = 5, 128 << 10
	late := func(id uint32) []byte { // nobody reads it: it must not wait
		return bytes.Repeat(append(frame(id, longest), make([]byte, longest)...), 2*kubeproxy.MaxHeld/longest)
	}
	for name, c := range map[string]struct {
		frame []byte
		goes  bool // the streams go on
	}{
		"ping":           {frame(spdyControl|6, 4, 0, 0, 0, 1), true},
		"unknown stream": {frame(99, 3, 1, 2, 3), true},
		"longest data":   {append(frame(99, 128<<10), make([]byte, 128<<10)...), true},
		"longer data":    {frame(99, 128<<10+1), false},
		"data after end": {append(frame(stdout, 1<<24), late(stdout)...), true},
		"data nowhere":   {late(99), true},
		"longer control": {frame(spdyControl|6, 513, 0, 0, 0, 1), false},
		"no id":          {frame(spdyControl|6, 3, 0, 0, 0, 1), false},
		"fourth stream":  {frame(spdyControl|1, 10, 0, 0, 0, 7), false},
		"settings":       {frame(spdyControl|4, 4, 0, 0, 0, 0), false},
		"headers":        {frame(spdyControl|8, 4, 0, 0, 0, 1), false},
		"reset":          {frame(spdyControl|3, 8, 0, 0, 0, 3, 0, 0, 0, 5), false},
		"goodbye":        {frame(spdyControl|7, 8, 0, 0, 0, 0, 0, 0, 0, 0), false},
	} {
		t.Run(name, func(t *testing.T) {
			input := make(chan error, 1)
			h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
				echo(c, 5)
				echo(c, 5)
				_, err := io.Copy(io.Discard, c.Stdin)
				input <- err
				<-ctx.Done()
				return ctx.Err()
			})
			r := rawSPDY(t, h)
			r.requireEcho(t)
			_, err := r.conn.Write(c.frame)
			require.NoError(t, err)
			if c.goes {
				r.requireEcho(t)
				require.NoError(t, r.conn.Close())
			}
			h.requireEnded(t, 3*time.Second)
			require.Error(t, <-input, "a cut input is not a whole one")
		})
	}
}

// One stream of each kind the command has, no other, in any order.
func TestSPDYStreamsBounded(t *testing.T) {
	for name, last := range map[string]string{"twice": "stdin", "not asked for": "stderr", "unknown": "data", "none": "", "right": "error"} {
		t.Run(name, func(t *testing.T) {
			h := newHalf(t, func(ctx context.Context, c *kubetest.Command) error {
				echo(c, 5)
				<-ctx.Done()
				return ctx.Err()
			})
			g := h.dial(t)
			c := upgradeSPDY(t, g)
			in, out := openStream(t, c, "stdin"), openStream(t, c, "stdout")
			s, err := c.CreateStream(http.Header{"streamType": {last}}, nil, false)
			require.NoError(t, err)
			defer s.Reset()      //nolint:errcheck // frees what waits unread
			if name == "right" { // positive control
				raw := &rawClient{out: out, write: func(p []byte) error { _, err := in.Write(p); return err }}
				raw.requireEcho(t)
				require.NoError(t, g.Close())
			}
			h.requireEnded(t, 3*time.Second)
		})
	}
}

// failingConn is a connection whose writes fail after left of them.
type failingConn struct {
	net.Conn
	left atomic.Int64
}

func (c *failingConn) Write(p []byte) (int, error) {
	if c.left.Add(-1) < 0 {
		return 0, net.ErrClosed
	}
	return c.Conn.Write(p)
}

type failingListener struct {
	net.Listener
	left int64
}

func (l failingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	fc := &failingConn{Conn: c}
	fc.left.Store(l.left)
	return fc, err
}

// Whichever write of the gateway fails, the request ends: the package never
// returns from a write to a stream whose reply failed.
func TestSPDYAnyWriteFails(t *testing.T) {
	opened := append(recordStreams(t), frame(3, 1, 'x')...) // an input that nobody reads when a later write fails
	noNewGoroutines(t)
	for left, ran := int64(0), false; !ran; left++ {
		require.Less(t, left, int64(200))
		ended := make(chan struct{})
		srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer close(ended)
			kubetest.Exec(func(_ context.Context, c *kubetest.Command) error {
				_, err := io.WriteString(c.Stdout, "done")
				ran = err == nil
				return err
			})(w, r)
		}))
		srv.Listener = failingListener{srv.Listener, left}
		srv.Start()
		c, err := net.Dial("tcp", srv.Listener.Addr().String())
		require.NoError(t, err)
		_, _ = c.Write(opened) // a server that closed already
		go func() { _, _ = io.Copy(io.Discard, c); _ = c.Close() }()
		if tc, ok := c.(*net.TCPConn); ok {
			_ = tc.SetReadDeadline(time.Now().Add(300 * time.Millisecond)) // the client of the run without a failure leaves
		}
		(&half{ended: ended}).requireEnded(t, 5*time.Second)
		srv.Close()
	}
}

// recordStreams is what a client sends to open the streams of an exec.
func recordStreams(t *testing.T) []byte {
	t.Helper()
	h := newHalf(t, func(ctx context.Context, _ *kubetest.Command) error { <-ctx.Done(); return nil })
	g := h.dial(t)
	g.sent = &bytes.Buffer{}
	c := upgradeSPDY(t, g)
	for _, s := range []string{"error", "stdin", "stdout"} {
		openStream(t, c, s)
	}
	b := bytes.Clone(g.sent.Bytes())
	require.NoError(t, g.Close())
	h.requireEnded(t, 3*time.Second)
	return b
}

// A message of any size passes in pieces.
func TestWebSocketMessageNotKept(t *testing.T) {
	const size = 40 << 20 // over what the websocket package takes for one message
	n := make(chan int64, 1)
	h := newHalf(t, func(_ context.Context, c *kubetest.Command) error {
		echo(c, 5)
		m, _ := io.CopyN(io.Discard, c.Stdin, size)
		n <- m
		return nil
	})
	c := rawWebSocket(t, h)
	c.requireEcho(t)
	require.NoError(t, c.write(make([]byte, size)))
	require.EqualValues(t, size, <-n)
	require.NoError(t, c.conn.Close())
	h.requireEnded(t, 3*time.Second)
}
