package siteconnector

import (
	"context"
	"io"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	sitev1 "github.com/werbot/werbot/gen/werbot/connector/site/v1"
)

// A WebSocket of a stream session (werbot connect) works until the client
// closes it; the session ends then, with the line of the request written.
func TestSiteStreamWebSocket(t *testing.T) {
	e := newEnv(t, func(c *sitev1.Config) { c.AllowWebsocket = true }, func(w http.ResponseWriter, r *http.Request) {
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow() //nolint:errcheck // echo
		for {
			typ, b, err := c.Read(r.Context())
			if err != nil || c.Write(r.Context(), typ, b) != nil {
				return
			}
		}
	})
	srv, cli := net.Pipe()
	e.s.Stream = struct{ io.ReadWriteCloser }{srv} // without deadlines, as the pipeline hands it over
	served := make(chan error, 1)
	go func() { served <- New().Serve(t.Context(), e.s) }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	hc := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return cli, nil }}}
	c, _, err := websocket.Dial(ctx, "ws://front.example.test/ws", &websocket.DialOptions{HTTPClient: hc}) //nolint:bodyclose // websocket.Dial owns the body
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, c.Write(ctx, websocket.MessageText, []byte("ping")))
		_, got, err := c.Read(ctx)
		require.NoError(t, err)
		assert.Equal(t, "ping", string(got))
		select {
		case err := <-served:
			t.Fatalf("the session ended under the WebSocket: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
	}
	require.NoError(t, c.Close(websocket.StatusNormalClosure, ""))
	select {
	case err := <-served:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal("the session did not end with the WebSocket")
	}
	entries := e.rec.Entries()
	require.Len(t, entries, 1)
	assert.Equal(t, http.StatusSwitchingProtocols, entries[0].Status)
}
