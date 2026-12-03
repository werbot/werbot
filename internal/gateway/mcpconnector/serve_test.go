package mcpconnector

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
)

// send sends one request without a body through the gateway and returns
// the answer's status and headers.
func (h *harness) send(method, path string, hdr map[string]string) (int, http.Header) {
	req, err := http.NewRequestWithContext(h.ctx, method, "http://127.0.0.1:10443"+path, http.NoBody)
	require.NoError(h.t, err)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	res, err := h.client().Do(req)
	require.NoError(h.t, err)
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	return res.StatusCode, res.Header
}

func TestServeRoutes(t *testing.T) {
	for _, tc := range []struct {
		method, path string
		status       int
		allow        string
		forwarded    bool
	}{
		{http.MethodPost, "/other", 404, "", false},
		{http.MethodGet, "/mcp/x", 404, "", false},
		{http.MethodPut, "/mcp", 405, "GET, POST, DELETE", false},
		{http.MethodPatch, "/mcp", 405, "GET, POST, DELETE", false},
		{http.MethodGet, "/mcp", 0, "", true},
		{http.MethodDelete, "/mcp", 0, "", true},
	} {
		h, up := upstreamHarness(t, mcptest.Options{})
		status, header := h.send(tc.method, tc.path, map[string]string{"Accept": "text/event-stream", "Mcp-Session-Id": "s-1"})
		name := tc.method + " " + tc.path
		if !tc.forwarded {
			require.Equal(t, tc.status, status, name)
			require.Equal(t, tc.allow, header.Get("Allow"), name)
			require.Empty(t, up.Hits(), name)
			continue
		}
		hits := up.Hits()
		require.Len(t, hits, 1, name)
		require.Equal(t, tc.method, hits[0].Method, name)
		require.Equal(t, "s-1", hits[0].Header.Get("Mcp-Session-Id"), name)
	}
}

func TestUpstream401OtherMethods(t *testing.T) {
	h, up := upstreamHarness(t, mcptest.Options{Stateless: true})
	h.secret = gateway.Secret{Kind: "bearer", Value: []byte("old")}
	var fail atomic.Bool
	fail.Store(true)
	h.hooks.RefreshCredential = func(context.Context) (gateway.Secret, error) {
		if fail.Load() {
			return gateway.Secret{}, errors.New("mcp upstream not connected")
		}
		return gateway.Secret{Kind: "bearer", Value: []byte("new")}, nil
	}
	list := `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`

	up.Fail401(1)
	status, body := h.post(list, legacy)
	require.Equal(t, http.StatusBadGateway, status, "a failed refresh")
	require.Equal(t, -32603, rpcCode(t, body))
	require.Contains(t, string(body), `"werbot: upstream unavailable"`)

	fail.Store(false)
	up.Fail401(2)
	status, _ = h.post(list, legacy)
	require.Equal(t, http.StatusUnauthorized, status, "the second 401 is passed through")
	require.Len(t, up.Hits(), 3)
}
