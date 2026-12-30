package httpstream

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stuckStream is a stream as an SSH channel is one: it has no deadlines, and
// its Close does not end a pending Read before the peer answered.
type stuckStream struct {
	io.Writer
	in     <-chan []byte
	closed chan struct{}
}

func (s stuckStream) Read(p []byte) (int, error) {
	b, ok := <-s.in
	if !ok {
		return 0, io.EOF
	}
	return copy(p, b), nil
}

func (s stuckStream) Close() error { close(s.closed); return nil }

// The end of the session ends a taken connection although the Read of its
// stream still waits for the peer.
func TestServeTakenOverStuckRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		in := make(chan []byte, 1)
		in <- []byte("GET / HTTP/1.1\r\nHost: stream\r\n\r\n")
		st := stuckStream{Writer: io.Discard, in: in, closed: make(chan struct{})}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		taken := make(chan struct{})
		srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { //nolint:gosec // no slow client
			c, _, err := http.NewResponseController(w).Hijack()
			if assert.NoError(t, err) {
				close(taken)
				echo(c)
			}
		})}
		s := takeover{served: make(chan error, 1)}
		go func() { s.served <- Serve(ctx, st, srv) }()
		<-taken
		s.lives(t, "the connection is taken")
		cancel()
		time.Sleep(takenGrace)
		synctest.Wait()
		select {
		case err := <-s.served:
			require.NoError(t, err)
		default:
			t.Fatal("Serve waits for the peer")
		}
		<-st.closed
		close(in) // the peer answers the close
	})
}

// Of the deadlines of a stream without them only one in the past acts, on the
// pending Read; no byte is lost by it.
func TestPumpedDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, end := net.Pipe()
		stream, _ := pump(struct{ io.ReadWriteCloser }{end})
		c := conn{stream}
		past := time.Unix(1, 0)
		read := make(chan error, 1)
		b := make([]byte, 4)
		go func() { _, err := io.ReadFull(c, b); read <- err }()
		require.NoError(t, c.SetReadDeadline(time.Now().Add(time.Second)))
		time.Sleep(time.Minute) // of the bubble
		require.Empty(t, read, "a deadline to come does not act")
		require.NoError(t, c.SetReadDeadline(past))
		require.ErrorIs(t, <-read, os.ErrDeadlineExceeded)
		require.NoError(t, c.SetReadDeadline(time.Now().Add(time.Hour)))
		go func() { _, err := c.Read(b); read <- err }()
		synctest.Wait()
		require.Empty(t, read, "a deadline to come lifts one in the past")
		require.NoError(t, c.SetDeadline(past))
		require.ErrorIs(t, <-read, os.ErrDeadlineExceeded)
		require.NoError(t, c.SetDeadline(time.Time{}))
		go func() { _, _ = io.WriteString(client, "ping"); _ = client.Close() }()
		_, err := io.ReadFull(c, b)
		require.NoError(t, err)
		assert.Equal(t, "ping", string(b))
		_, err = c.Read(b)
		require.ErrorIs(t, err, io.EOF)
		require.NoError(t, c.Close())
	})
}

// panicStream panics in its second Read.
type panicStream struct {
	net.Conn
	reads atomic.Int32
}

func (s *panicStream) Read(p []byte) (int, error) {
	if s.reads.Add(1) == 2 {
		panic("the stream broke")
	}
	return s.Conn.Read(p)
}

// A panic of the stream ends its session as a panic of Serve, which the
// pipeline recovers, and not the gateway.
func TestServeStreamPanics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, end := net.Pipe()
		defer client.Close() //nolint:errcheck // net.Pipe
		served := make(chan any, 1)
		srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })} //nolint:gosec // no slow client
		go func() {
			defer func() { served <- recover() }()
			_ = Serve(t.Context(), struct{ io.ReadWriteCloser }{&panicStream{Conn: end}}, srv)
		}()
		_, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: stream\r\n\r\n")
		require.NoError(t, err)
		assert.Contains(t, fmt.Sprint(<-served), "the stream broke")
	})
}
