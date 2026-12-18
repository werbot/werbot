package werbottest

import (
	"context"
	"errors"
	"net"
	"net/http"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// hostGuard records the host of every request and refuses any host but
// 127.0.0.1, so the test itself never reaches the network.
type hostGuard struct {
	next  http.RoundTripper
	mu    sync.Mutex
	hosts []string
}

func (g *hostGuard) RoundTrip(r *http.Request) (*http.Response, error) {
	g.mu.Lock()
	g.hosts = append(g.hosts, r.URL.Host)
	g.mu.Unlock()
	if h, _, err := net.SplitHostPort(r.URL.Host); err != nil || h != "127.0.0.1" {
		return nil, errors.New("hostGuard: request outside 127.0.0.1 refused")
	}
	return g.next.RoundTrip(r)
}

func (g *hostGuard) seen() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.hosts)
}

// TestStartDownloadsNoFeeds: the feed jobs a server runs on start
// (blocklist.refresh, geoip.refresh) run, but never ask a host outside
// 127.0.0.1.
func TestStartDownloadsNoFeeds(t *testing.T) {
	g := &hostGuard{next: http.DefaultTransport}
	http.DefaultTransport = g
	t.Cleanup(func() { http.DefaultTransport = g.next }) // runs after the server stopped
	s := Start(t, Options{})

	sys := dbtest.SystemPool(t, s.Pool)
	require.Eventually(t, func() bool {
		var n int
		require.NoError(t, sys.QueryRow(context.Background(), `SELECT count(DISTINCT kind) FROM river_job
			WHERE kind IN ('blocklist.refresh', 'geoip.refresh') AND (state = 'completed' OR errors IS NOT NULL)`).Scan(&n))
		return n == 2
	}, 30*time.Second, 100*time.Millisecond, "both feed jobs finished an attempt")
	hosts := g.seen()
	assert.Contains(t, hosts, "127.0.0.1:1", "positive control: the feed downloads went through the guard")
	for _, h := range hosts {
		host, _, _ := net.SplitHostPort(h)
		assert.Equal(t, "127.0.0.1", host, "request to %s", h)
	}
}
