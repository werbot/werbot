package httpserver_test

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

// h2Server serves h over HTTP/2 with TLS until the test ends; the channel gets
// a value once the server accepted a connection.
func h2Server(t *testing.T, h http.HandlerFunc) (*httptest.Server, <-chan struct{}) {
	t.Helper()
	accepted := make(chan struct{}, 1)
	srv := httptest.NewUnstartedServer(h)
	srv.EnableHTTP2 = true
	srv.Config.ConnState = func(_ net.Conn, st http.ConnState) {
		if st != http.StateNew {
			return
		}
		select {
		case accepted <- struct{}{}:
		default:
		}
	}
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv, accepted
}

// A client whose handshake ends after the shutdown began gets its GOAWAY.
func TestShutdownLateHandshake(t *testing.T) {
	srv, accepted := h2Server(t, func(http.ResponseWriter, *http.Request) {})
	addr := srv.Listener.Addr().String()
	c, err := net.Dial("tcp", addr)
	require.NoError(t, err)
	defer c.Close() //nolint:errcheck // test client
	<-accepted      // else the listener's close resets the connection

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- httpserver.Shutdown(ctx, srv.Config) }()
	require.Eventually(t, func() bool {
		probe, err := net.Dial("tcp", addr)
		if err == nil {
			_ = probe.Close()
		}
		return err != nil
	}, 5*time.Second, 10*time.Millisecond, "the shutdown began")
	tc := tls.Client(c, &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, ServerName: "example.com",
		NextProtos: []string{"h2"}, MinVersion: tls.VersionTLS13})
	_, err = io.WriteString(tc, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00") // the preface and empty SETTINGS
	require.NoError(t, err)
	assert.NoError(t, <-done, "the connection ended before the limit")
}

// A request that does not end holds the shutdown until ctx ends, past the
// first retry and no longer.
func TestShutdownKeepsRunningRequest(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	srv, _ := h2Server(t, func(http.ResponseWriter, *http.Request) { close(entered); <-release })
	got := make(chan error, 1)
	go func() {
		res, err := srv.Client().Get(srv.URL)
		if err == nil {
			_ = res.Body.Close()
		}
		got <- err
	}()
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), 1200*time.Millisecond)
	defer cancel()
	assert.ErrorIs(t, httpserver.Shutdown(ctx, srv.Config), context.DeadlineExceeded)
	assert.Error(t, ctx.Err(), "it gave up only when ctx ended")
	close(release)
	assert.NoError(t, <-got, "the request was not cut")
}
