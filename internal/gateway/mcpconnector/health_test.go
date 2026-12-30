package mcpconnector

import (
	"bufio"
	"context"
	"encoding/pem"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/gateway"
	"github.com/werbot/werbot/internal/gateway/connectortest"
)

// certPEM is the PEM of the certificate of srv.
func certPEM(srv *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

func TestRedirectOtherHost(t *testing.T) {
	_, sdk := mcptest.NewHandler(mcptest.Options{Stateless: true})
	var mu sync.Mutex
	var moved []string
	var target string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/mcp" {
			http.Redirect(w, r, target, http.StatusTemporaryRedirect)
			return
		}
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		moved = append(moved, string(body))
		mu.Unlock()
		r.Body, r.URL.Path = io.NopCloser(strings.NewReader(string(body))), "/mcp"
		sdk.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	h := newHarness(t, srv.URL+"/mcp", certPEM(srv))
	u, err := url.Parse(srv.URL)
	require.NoError(t, err)

	target = "https://localhost:" + u.Port() + "/moved"
	status, body := h.post(callBody("echo", `{}`), legacy)
	require.Equal(t, 200, status)
	require.Contains(t, string(body), `"isError":true`)
	require.Contains(t, string(body), "werbot: upstream unavailable: ")
	require.Contains(t, string(body), "redirect to another host is not allowed")
	require.NotContains(t, string(body), "/moved", "the path can hold a token")
	require.Empty(t, moved)

	target = srv.URL + "/moved"
	status, body = h.post(callBody("echo", `{"a":1}`), legacy)
	require.Equal(t, 200, status, "%s", body)
	require.Equal(t, []string{callBody("echo", `{"a":1}`)}, moved, "the same host gets the body again")
}

func TestHumanResponseStreamed(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\",\"params\":{}}\n\n")
		_ = http.NewResponseController(w).Flush()
		time.Sleep(time.Second)
		_, _ = io.WriteString(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{}}\n\n")
	}))
	t.Cleanup(srv.Close)
	h := newHarness(t, srv.URL+"/mcp", certPEM(srv))
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, endpoint, strings.NewReader(callBody("echo", `{}`)))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	start := time.Now()
	res, err := h.client().Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, "text/event-stream", res.Header.Get("Content-Type"))
	br := bufio.NewReader(res.Body)
	for line := ""; line != "\n"; {
		line, err = br.ReadString('\n')
		require.NoError(t, err)
	}
	require.Less(t, time.Since(start), 900*time.Millisecond, "the first event waited for the end of the answer")
	rest, err := io.ReadAll(br)
	require.NoError(t, err)
	require.Contains(t, string(rest), `"id":7`)
}

func TestUpstreamDialsThroughSession(t *testing.T) {
	_, sdk := mcptest.NewHandler(mcptest.Options{Stateless: true})
	srv := httptest.NewUnstartedServer(sdk)
	ln, accepts := connectortest.CountAccepts(srv.Listener)
	srv.Listener = ln
	srv.StartTLS()
	t.Cleanup(srv.Close)
	h := newHarness(t, srv.URL+"/mcp", certPEM(srv))
	for range 2 {
		status, _ := h.post(callBody("echo", `{}`), legacy)
		require.Equal(t, 200, status)
	}
	require.Positive(t, h.dials.Load())
	require.Eventually(t, func() bool { return accepts() == int(h.dials.Load()) }, time.Second, 10*time.Millisecond,
		"the upstream accepted connections that did not come through Session.Dial")
	_, marked := any(New()).(gateway.TargetDialer)
	require.True(t, marked)
}

// probeResource is an mcp resource at url trusting caPEM.
func probeResource(t *testing.T, url, caPEM string) gateway.Resource {
	raw, err := protojson.Marshal(&mcpv1.Config{Url: url, CaPem: caPEM})
	require.NoError(t, err)
	return gateway.Resource{ID: uuid.New(), Name: "issues", Type: "mcp", Config: raw}
}

func TestProbe(t *testing.T) {
	var status atomic.Int32
	var got atomic.Value
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got.Store(r.Method + " " + r.URL.Path + " " + r.Header.Get("Mcp-Protocol-Version") + " " +
			r.Header.Get("Mcp-Method") + " " + r.Header.Get("Authorization") + string(body))
		w.WriteHeader(int(status.Load()))
	}))
	t.Cleanup(srv.Close)
	r := probeResource(t, srv.URL+"/mcp", certPEM(srv))
	_, prober := any(New()).(gateway.Prober)
	require.True(t, prober)
	var d net.Dialer
	for code, want := range map[int32]string{200: "", 202: "", 400: "", 401: "", 403: "", 405: "",
		404: "mcp endpoint not found", 500: "upstream answered 500", 302: "upstream answered 302"} {
		status.Store(code)
		err := New().Probe(t.Context(), r, d.DialContext)
		if want == "" {
			require.NoError(t, err, code)
		} else {
			require.EqualError(t, err, want)
		}
		require.Equal(t, "POST /mcp 2026-07-28 server/discover "+discover, got.Load())
	}

	err := New().Probe(t.Context(), probeResource(t, "https://127.0.0.1:1/path-token?apiKey=query-token", ""), d.DialContext)
	require.ErrorContains(t, err, "127.0.0.1:1", "control: the server cannot be reached")
	require.NotContains(t, err.Error(), "token", "the path and the query can hold a token")
}

func TestProbeUsesDial(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	t.Cleanup(srv.Close)
	r := probeResource(t, srv.URL+"/mcp", certPEM(srv))
	var dials atomic.Int32
	var d net.Dialer
	require.NoError(t, New().Probe(t.Context(), r, func(ctx context.Context, network, address string) (net.Conn, error) {
		dials.Add(1)
		return d.DialContext(ctx, network, address)
	}))
	require.EqualValues(t, 1, dials.Load())
	refused := errors.New("target not allowed")
	err := New().Probe(t.Context(), r, func(context.Context, string, string) (net.Conn, error) { return nil, refused })
	require.ErrorIs(t, err, refused)
}
