package esconnector

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// TestDialsTarget: the pipeline checks the target of the connector (Ruling C11).
func TestDialsTarget(t *testing.T) {
	var c gateway.Connector = Connector{}
	_, ok := c.(gateway.TargetDialer)
	assert.True(t, ok)
	assert.Equal(t, "elasticsearch", c.Type())
	assert.Equal(t, []gateway.Kind{gateway.KindStream}, c.Kinds())
}

// TestDialUsesSessionDialer: the database is dialled through Session.Dial
// over tcp at the url's host and port, 9200 without one.
func TestDialUsesSessionDialer(t *testing.T) {
	es := startES(t, nil)
	var mu sync.Mutex
	var dials []string
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		mu.Lock()
		dials = append(dials, network+" "+addr)
		mu.Unlock()
		return tcpDial(ctx, "tcp", es.Listener.Addr().String())
	}
	g := serveGW(t, es, gwOpts{dial: dial, cfg: func(c *elasticsearchv1.Config) { c.Url = "http://es.internal" }})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/", "").Status)
	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"tcp es.internal:9200"}, dials)
	assert.Equal(t, "es.internal:9200", es.requests()[0].Host)
}

// TestESTransportNoProxy: proxies from the environment are never used
// (Ruling C11): the database gets an origin-form request through Session.Dial.
func TestESTransportNoProxy(t *testing.T) {
	t.Setenv("HTTP_PROXY", "http://proxy.example:3128")
	t.Setenv("HTTPS_PROXY", "http://proxy.example:3128")
	es := startES(t, nil)
	var dials []string
	g := serveGW(t, es, gwOpts{cfg: func(c *elasticsearchv1.Config) { c.Url = "http://es.internal:9200" },
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials = append(dials, addr)
			return tcpDial(ctx, network, es.Listener.Addr().String())
		}})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/", "").Status)
	assert.Equal(t, []string{"es.internal:9200"}, dials)
	assert.Equal(t, "/", es.requests()[0].URI)
}

// TestConnectorLifecycle (contract P1 §3.3): a cancel ends Serve within 1s
// without an error or leaked goroutines; no secret in the error or the
// log; the querylog line reaches Recording.Event.
func TestConnectorLifecycle(t *testing.T) {
	var logs syncLog
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	es := startES(t, func(w http.ResponseWriter, _ *http.Request) { esJSON(w, http.StatusUnauthorized, `{"error":"bad"}`) })
	base := runtime.NumGoroutine()

	g := serveGW(t, es, gwOpts{})
	require.Equal(t, http.StatusUnauthorized, g.do(t, "GET", "/", "").Status)
	require.Eventually(t, func() bool { return len(g.rec.Entries()) == 1 }, 2*time.Second, 10*time.Millisecond, "Recording.Event gets the line")
	t0 := time.Now()
	g.stop()
	require.NoError(t, g.ended(t), "a cancel is not an error")
	require.Less(t, time.Since(t0), time.Second)
	g.hc.CloseIdleConnections()
	for deadline := time.Now().Add(2 * time.Second); runtime.NumGoroutine() > base && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	require.LessOrEqual(t, runtime.NumGoroutine(), base, "goroutines are left after the session")

	g = serveGW(t, es, gwOpts{dial: func(context.Context, string, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: io.ErrClosedPipe}
	}})
	g.do(t, "GET", "/", "")
	g.stop()
	err := g.ended(t)
	if strings.Contains(logs.String(), marker) || (err != nil && strings.Contains(err.Error(), marker)) {
		t.Fatal("a credential reached the error or the log")
	}
}

// syncLog is a log buffer safe for concurrent writes.
type syncLog struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *syncLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *syncLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}
