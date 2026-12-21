package webui_test

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/webui"
)

// A client that starts to speak HTTP/2 just after the shutdown began does not
// hold it until its limit of 10s.
func TestRunStopLateHTTP2(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- webui.Run(ctx, webui.Config{Addr: addr, APIURL: "http://127.0.0.1:1"}, fstest.MapFS{}, slog.New(slog.DiscardHandler))
	}()
	var c net.Conn
	require.Eventually(t, func() bool {
		var err error
		c, err = net.Dial("tcp", addr)
		return err == nil
	}, 5*time.Second, 10*time.Millisecond)
	defer c.Close() //nolint:errcheck // test client
	// Accepted after c: without it the listener's close may reset c.
	res, err := http.Get("http://" + addr + "/healthz")
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())

	begin := time.Now()
	cancel()
	require.Eventually(t, func() bool {
		probe, err := net.Dial("tcp", addr)
		if err == nil {
			_ = probe.Close()
		}
		return err != nil
	}, 2*time.Second, 10*time.Millisecond, "the listener closed")
	_, err = io.WriteString(c, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00") // the preface and empty SETTINGS
	require.NoError(t, err)
	assert.NoError(t, <-done)
	assert.Less(t, time.Since(begin), 5*time.Second)
}
