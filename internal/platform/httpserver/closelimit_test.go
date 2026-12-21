package httpserver_test

import (
	"context"
	"crypto/rand"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/httpserver"
)

// The limiter ends the write to a client that does not read after CloseLimit,
// and only that stream of the connection; it may be called again later.
func TestCloseLimiter(t *testing.T) {
	limits, ended := make(chan func(), 1), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/other", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("/stalled", func(w http.ResponseWriter, r *http.Request) {
		defer close(ended)
		limits <- httpserver.CloseLimiter(r.Context())
		chunk := make([]byte, 32<<10)
		_, _ = rand.Read(chunk)
		for {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	})
	srv := httptest.NewUnstartedServer(httpserver.KeepWriter(mux))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)

	stalled, err := srv.Client().Get(srv.URL + "/stalled")
	require.NoError(t, err)
	defer func() { _ = stalled.Body.Close() }()
	limit := <-limits
	select {
	case <-ended:
		t.Fatal("the write ended without a limit")
	case <-time.After(httpserver.CloseLimit / 4):
	}
	start := time.Now()
	limit()
	select {
	case <-ended:
	case <-time.After(httpserver.CloseLimit + time.Second):
		t.Fatal("the write is still blocked")
	}
	assert.GreaterOrEqual(t, time.Since(start), httpserver.CloseLimit-100*time.Millisecond)

	reused := false
	ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/other", nil)
	require.NoError(t, err)
	res, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = res.Body.Close() }()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	assert.Equal(t, "ok", string(body))
	assert.True(t, reused, "the connection goes on")

	for range 10 { // the server gives up the response writer soon after the handler returned
		limit()
		time.Sleep(10 * time.Millisecond)
	}
}
