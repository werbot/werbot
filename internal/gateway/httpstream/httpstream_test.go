package httpstream

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type ctxKey struct{}

// get sends GET / on c and reads the answer's body.
func get(t *testing.T, c net.Conn, br *bufio.Reader) string {
	t.Helper()
	require.NoError(t, c.SetDeadline(time.Now().Add(5*time.Second)))
	req, err := http.NewRequest(http.MethodGet, "http://stream/", nil)
	require.NoError(t, err)
	require.NoError(t, req.Write(c))
	res, err := http.ReadResponse(br, req)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return string(body)
}

func TestServeRequestsUntilClientCloses(t *testing.T) {
	client, stream := net.Pipe()
	ctx := context.WithValue(t.Context(), ctxKey{}, "session")
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 1 && r.ProtoMinor == 1 && r.Context().Value(ctxKey{}) == "session" {
			_, _ = io.WriteString(w, "HTTP/1.1 session")
		}
	})}
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, stream, srv) }()
	br := bufio.NewReader(client)
	for range 2 { // keep-alive: both on the one stream
		require.Equal(t, "HTTP/1.1 session", get(t, client, br))
	}
	require.NoError(t, client.Close())
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("Serve did not return after the client closed")
	}
}

func TestServeCancelWaitsForHandler(t *testing.T) {
	client, stream := net.Pipe()
	defer client.Close()
	ctx, cancel := context.WithCancel(t.Context())
	started := make(chan struct{})
	var done atomic.Bool
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
		time.Sleep(50 * time.Millisecond)
		done.Store(true)
	})}
	served := make(chan error, 1)
	go func() { served <- Serve(ctx, stream, srv) }()
	go func() {
		req, _ := http.NewRequest(http.MethodGet, "http://stream/", nil)
		_ = req.Write(client)
		_, _ = io.Copy(io.Discard, client)
	}()
	<-started
	cancel()
	select {
	case err := <-served:
		require.NoError(t, err)
		require.True(t, done.Load(), "Serve returned before the request in flight ended")
	case <-time.After(time.Second):
		t.Fatal("Serve did not return within 1s of the cancel")
	}
}

// noDeadlines is a stream without deadlines.
type noDeadlines struct{ io.ReadWriteCloser }

func TestConnDeadlines(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := conn{a}
	require.NoError(t, c.SetReadDeadline(time.Now().Add(-time.Second)))
	_, err := c.Read(make([]byte, 1))
	require.ErrorIs(t, err, os.ErrDeadlineExceeded, "the deadline reached the stream")
	require.NoError(t, c.SetDeadline(time.Time{}))
	require.NoError(t, c.SetWriteDeadline(time.Time{}))

	n := conn{noDeadlines{b}}
	require.NoError(t, n.SetDeadline(time.Now()))
	require.NoError(t, n.SetReadDeadline(time.Now()))
	require.NoError(t, n.SetWriteDeadline(time.Now()))
	require.Equal(t, loopback, n.LocalAddr())
	require.Equal(t, loopback, n.RemoteAddr())
}

func TestServeCanceledBeforeAccept(t *testing.T) {
	_, stream := net.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.NoError(t, Serve(ctx, stream, &http.Server{ReadHeaderTimeout: time.Second, Handler: http.NotFoundHandler()}))
}
