package gateway

import (
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"runtime/debug"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The shares of docs/scaling.md, in MiB, and what they leave for the process.
func TestMemoryShares(t *testing.T) {
	for limit, want := range map[int64]struct{ window, commands, rest float64 }{
		0:    {256, 384, 384}, // none is set
		450:  {112.5, 168.75, 168.75},
		700:  {175, 262.5, 262.5},
		920:  {230, 345, 345},
		1600: {400, 600, 600},
		1843: {460.75, 691.125, 691.125},
	} {
		bytes := limit << 20
		if limit == 0 {
			limit, bytes = defaultMemory>>20, math.MaxInt64
		}
		window, commands := MemoryShares(bytes)
		mib := func(n int64) float64 { return float64(n) / (1 << 20) }
		rest := limit<<20 - window - commands
		assert.Equal(t, []float64{want.window, want.commands, want.rest}, []float64{mib(window), mib(commands), mib(rest)}, limit)
	}
	window, _ := MemoryShares(debug.SetMemoryLimit(-1))
	assert.Equal(t, window, newWindowBudget().limit)
}

// A stream of the tunnel that the gateway does not read holds no more than its buffer, and
// the other streams go on.
func TestTunnelStreamBuffer(t *testing.T) {
	var sent atomic.Int64
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			return
		}
		for b := make([]byte, 16<<10); r.Context().Err() == nil; {
			n, err := w.Write(b)
			if sent.Add(int64(n)); err != nil {
				return
			}
		}
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	e := newTunnelEnv(t, nil, time.Hour)
	tr := newTransport(srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs, e.c.certs, "example.com") // the name in the certificate of httptest
	defer tr.CloseIdleConnections()
	c := &http.Client{Transport: tr}
	const streams = 5 // together more than any single one could hold
	for range streams {
		res, err := c.Get(srv.URL) //nolint:noctx // ends with the test
		require.NoError(t, err)
		defer res.Body.Close()
	}
	var last int64
	require.Eventually(t, func() bool {
		n := sent.Load()
		still := n > 0 && n == last
		last = n
		return still
	}, 10*time.Second, 200*time.Millisecond)
	assert.InDelta(t, streams<<20, last, streams*(64<<10), "with what the server holds")
	res, err := c.Get(srv.URL + "/other") //nolint:noctx // ends with the test
	require.NoError(t, err)
	_, err = io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	require.NoError(t, res.Body.Close())
}
