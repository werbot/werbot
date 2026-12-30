package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// get sends a GET of uri to srv with h and decodes the JSON answer into out.
func get(t *testing.T, srv *httptest.Server, uri string, h http.Header, out any) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, srv.URL+uri, nil)
	require.NoError(t, err)
	req.Header = h
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	require.Equal(t, http.StatusOK, res.StatusCode)
	require.NoError(t, json.NewDecoder(res.Body).Decode(out))
}

// Any path answers its method, URI, Host and headers, cookies included.
func TestEcho(t *testing.T) {
	srv := httptest.NewServer(&server{})
	t.Cleanup(srv.Close)
	var e echo
	get(t, srv, "/echo/x?q=1", http.Header{"X-Probe": {"seen"}, "Cookie": {"a=b"}}, &e)
	assert.Equal(t, http.MethodGet, e.Method)
	assert.Equal(t, "/echo/x?q=1", e.URI)
	assert.Equal(t, strings.TrimPrefix(srv.URL, "http://"), e.Host)
	assert.Equal(t, []string{"seen"}, e.Headers["X-Probe"])
	assert.Equal(t, []string{"a=b"}, e.Headers["Cookie"])
}

// /seen lists every request URI received, in order, itself included.
func TestSeen(t *testing.T) {
	srv := httptest.NewServer(&server{})
	t.Cleanup(srv.Close)
	var e echo
	get(t, srv, "/one", nil, &e)
	get(t, srv, "/two?x", nil, &e)
	var seen []string
	get(t, srv, "/seen", nil, &seen)
	assert.Equal(t, []string{"/one", "/two?x", "/seen"}, seen)
}

// /ws echoes every WebSocket message.
func TestWebSocket(t *testing.T) {
	srv := httptest.NewServer(&server{})
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/ws", nil) //nolint:bodyclose // websocket.Dial owns the body
	require.NoError(t, err)
	defer func() { _ = c.CloseNow() }()
	for _, msg := range []string{"ping", "pong"} {
		require.NoError(t, c.Write(ctx, websocket.MessageText, []byte(msg)))
		_, got, err := c.Read(ctx)
		require.NoError(t, err)
		assert.Equal(t, msg, string(got))
	}
}
