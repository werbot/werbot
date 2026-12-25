package httpstream

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// takeover is a Serve whose one request takes the connection over and runs take
// with it; the client has read the greeting take's connection starts with.
type takeover struct {
	client net.Conn
	cancel context.CancelFunc // ends the session
	served chan error
}

func serveTakeover(t *testing.T, wrap func(net.Conn) io.ReadWriteCloser, take func(ctx context.Context, c net.Conn)) takeover {
	t.Helper()
	client, end := net.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	s := takeover{client: client, cancel: cancel, served: make(chan error, 1)}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { //nolint:gosec // net.Pipe has no slow client
		c, _, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		_, _ = c.Write([]byte("mine"))
		take(r.Context(), c)
	})}
	go func() { s.served <- Serve(ctx, wrap(end), srv) }()
	_, err := io.WriteString(client, "GET / HTTP/1.1\r\nHost: stream\r\n\r\n")
	require.NoError(t, err)
	_, err = io.ReadFull(client, make([]byte, len("mine")))
	require.NoError(t, err)
	return s
}

// lives fails when Serve returned although every goroutine waits.
func (s takeover) lives(t *testing.T, why string) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-s.served:
		t.Fatalf("Serve returned (%v): %s", err, why)
	default:
	}
}

// ends fails when Serve still runs although every goroutine waits, or when the
// stream is open after it.
func (s takeover) ends(t *testing.T) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-s.served:
		require.NoError(t, err)
	default:
		t.Fatal("Serve still runs")
	}
	_, err := s.client.Read(make([]byte, 1))
	require.Error(t, err, "the stream is closed")
}

// echo answers what c sends until it leaves.
func echo(c net.Conn) {
	defer c.Close() //nolint:errcheck // net.Pipe
	_, _ = io.Copy(c, c)
}

// roundTrip shows that the taken connection still carries both directions.
func (s takeover) roundTrip(t *testing.T) {
	t.Helper()
	_, err := io.WriteString(s.client, "ping")
	require.NoError(t, err)
	got := make([]byte, 4)
	_, err = io.ReadFull(s.client, got)
	require.NoError(t, err)
	assert.Equal(t, "ping", string(got))
}

// A connection that a request took over keeps the session until the one who
// took it closes it, and the session waits for the handler. A synctest bubble
// also fails on a goroutine that stays.
func TestServeTakenOver(t *testing.T) {
	t.Run("a stream with deadlines", func(t *testing.T) {
		testTakenOver(t, func(c net.Conn) io.ReadWriteCloser { return c })
	})
	t.Run("a stream without", func(t *testing.T) { // as every stream of the gateway
		testTakenOver(t, func(c net.Conn) io.ReadWriteCloser { return struct{ io.ReadWriteCloser }{c} })
	})
}

func testTakenOver(t *testing.T, wrap func(net.Conn) io.ReadWriteCloser) {
	t.Helper()
	t.Run("the client closes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := serveTakeover(t, wrap, func(_ context.Context, c net.Conn) { echo(c) })
			defer s.cancel()
			s.lives(t, "the connection is taken")
			s.roundTrip(t)
			require.NoError(t, s.client.Close())
			s.ends(t)
		})
	})
	t.Run("the handler closes and goes on", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			leave := make(chan struct{})
			s := serveTakeover(t, wrap, func(_ context.Context, c net.Conn) { _ = c.Close(); <-leave })
			defer s.cancel()
			s.lives(t, "the handler runs")
			close(leave)
			s.ends(t)
		})
	})
	t.Run("the handler returns before the connection closes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := serveTakeover(t, wrap, func(_ context.Context, c net.Conn) { go echo(c) })
			defer s.cancel()
			s.lives(t, "the connection is open")
			s.roundTrip(t)
			require.NoError(t, s.client.Close())
			s.ends(t)
		})
	})
	t.Run("the session ends", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			leave := make(chan struct{})
			s := serveTakeover(t, wrap, func(_ context.Context, c net.Conn) { echo(c); <-leave })
			s.lives(t, "the connection is taken")
			s.cancel()
			s.lives(t, "the owner has takenGrace to end it")
			time.Sleep(takenGrace) // of the bubble
			_, err := s.client.Read(make([]byte, 1))
			require.ErrorIs(t, err, io.EOF, "the connection is closed after it")
			s.lives(t, "the handler runs, as one of a request in flight")
			close(leave)
			s.ends(t)
		})
	})
	t.Run("the session ends and nobody closes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := serveTakeover(t, wrap, func(context.Context, net.Conn) {})
			s.lives(t, "the connection is open")
			s.cancel()
			time.Sleep(takenGrace - 1)
			s.lives(t, "the owner has takenGrace to end it")
			time.Sleep(time.Nanosecond)
			s.ends(t)
		})
	})
	t.Run("the session ends and the owner says why", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := serveTakeover(t, wrap, func(ctx context.Context, c net.Conn) {
				<-ctx.Done()
				time.Sleep(takenGrace / 2)
				_, err := io.WriteString(c, "over")
				assert.NoError(t, err)
				_ = c.Close()
			})
			s.cancel()
			start := time.Now()
			got, err := io.ReadAll(s.client)
			require.NoError(t, err)
			assert.Equal(t, "over", string(got))
			s.ends(t)
			assert.Equal(t, takenGrace/2, time.Since(start), "an owner that closes ends the session at once")
		})
	})
	t.Run("the handler panics", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			s := serveTakeover(t, wrap, func(context.Context, net.Conn) { panic(http.ErrAbortHandler) })
			defer s.cancel()
			s.ends(t)
		})
	})
}

// A connection that no request took over is closed with the end of the
// session, a request in flight or none yet.
func TestServeEndsOrdinaryAtOnce(t *testing.T) {
	for name, request := range map[string]string{"in flight": "GET / HTTP/1.1\r\nHost: stream\r\n\r\n", "none yet": ""} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, end := net.Pipe()
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				srv := &http.Server{Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })} //nolint:gosec // net.Pipe has no slow client
				s := takeover{client: client, cancel: cancel, served: make(chan error, 1)}
				if request == "" {
					cancel() // before the server accepts
				}
				start := time.Now()
				go func() { s.served <- Serve(ctx, end, srv) }()
				if request != "" {
					_, err := io.WriteString(client, request)
					require.NoError(t, err)
					s.lives(t, "the request is in flight")
					cancel()
				}
				s.ends(t)
				assert.Zero(t, time.Since(start))
			})
		})
	}
}
