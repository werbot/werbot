package esconnector

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
)

// countDials is a tcp dial to addr that counts its calls in n.
func countDials(n *atomic.Int32, addr string) func(ctx context.Context, network, address string) (net.Conn, error) {
	return func(ctx context.Context, network, _ string) (net.Conn, error) {
		n.Add(1)
		return tcpDial(ctx, network, addr)
	}
}

// TestESOneDatabaseConnection: the requests of a session share one
// database connection (Ruling T9-b).
func TestESOneDatabaseConnection(t *testing.T) {
	es := startES(t, nil)
	var dials atomic.Int32
	g := serveGW(t, es, gwOpts{dial: countDials(&dials, es.Listener.Addr().String())})
	for range 3 {
		require.Equal(t, http.StatusOK, g.do(t, "GET", "/a/_search", "").Status)
	}
	require.Equal(t, http.StatusOK, g.do(t, "POST", "/a/_doc", `{"a":1}`).Status)
	assert.EqualValues(t, 1, dials.Load())
}

// TestESReconnects: after a reply with Connection: close, and after the
// database closed the idle connection, the next request (a write, sent
// once) goes on a new connection.
func TestESReconnects(t *testing.T) {
	held := make(chan struct{})
	t.Cleanup(func() { close(held) })
	es := startES(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/close": // Connection: close, the connection still open
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nConnection: close\r\nContent-Length: 2\r\n\r\n{}"))
				<-held
				_ = conn.Close()
			}
		case "/drop": // the reply, then the connection closes without a word
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_, _ = conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}"))
				_ = conn.Close()
			}
		default:
			esJSON(w, http.StatusCreated, `{"result":"created"}`)
		}
	})
	var dials atomic.Int32
	g := serveGW(t, es, gwOpts{dial: countDials(&dials, es.Listener.Addr().String())})
	require.Equal(t, http.StatusOK, g.do(t, "GET", "/close", "").Status)
	require.Equal(t, http.StatusCreated, g.do(t, "PUT", "/logs/_doc/1", `{"a":1}`).Status)
	assert.EqualValues(t, 2, dials.Load())

	require.Equal(t, http.StatusOK, g.do(t, "GET", "/drop", "").Status)
	time.Sleep(20 * time.Millisecond) // the database's FIN reaches the gateway
	require.Equal(t, http.StatusCreated, g.do(t, "PUT", "/logs/_doc/2", `{"a":2}`).Status)
	assert.EqualValues(t, 3, dials.Load())
	assert.Len(t, es.requests(), 4, "every request reached the database once")
}

// TestESDatabaseTLS: an https resource is reached over TLS verified with
// its ca_pem; without it the certificate is not trusted: the gateway's 502.
func TestESDatabaseTLS(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		esJSON(w, http.StatusOK, `{"tls":true}`)
	}))
	t.Cleanup(srv.Close)
	ca := string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
	es := &fakeES{Server: srv}
	g := serveGW(t, es, gwOpts{cfg: func(c *elasticsearchv1.Config) { c.CaPem = ca }})
	r := g.do(t, "GET", "/", "")
	require.Equal(t, http.StatusOK, r.Status)
	assert.JSONEq(t, `{"tls":true}`, r.Body)

	g = serveGW(t, es, gwOpts{}) // the system roots do not trust the test certificate
	assert.Equal(t, http.StatusBadGateway, g.do(t, "GET", "/", "").Status)
}

// TestESReplyHeadBounds: more than max1xx informational replies, and a
// switch of protocols nobody asked for, are the gateway's 502.
func TestESReplyHeadBounds(t *testing.T) {
	es := startES(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/switch" {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_, _ = conn.Write([]byte("HTTP/1.1 101 Switching Protocols\r\nUpgrade: x\r\nConnection: Upgrade\r\n\r\n"))
				_ = conn.Close()
			}
			return
		}
		for range max1xx + 1 {
			w.WriteHeader(http.StatusEarlyHints)
		}
		esJSON(w, http.StatusOK, `{}`)
	})
	g := serveGW(t, es, gwOpts{})
	assert.Equal(t, http.StatusBadGateway, g.do(t, "GET", "/hints", "").Status)
	assert.Equal(t, http.StatusBadGateway, g.do(t, "GET", "/switch", "").Status)
}
