package gateway

import (
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

func exactAnswer() error {
	return connect.NewError(connect.CodeUnauthenticated, errors.New("gateway instance does not exist"))
}

// removals runs e with a short removedAfter and returns how often it said that the
// instance is removed.
func (e *tunnelEnv) removals(t *testing.T) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	e.c.removedAfter, e.c.backoffMax = 150*time.Millisecond, 20*time.Millisecond
	e.c.onRemoved = func() { n.Add(1) }
	e.run(t, nil)
	return &n
}

// TestRemovedCount: the count begins with the first exact answer, another one after the
// time ends the sessions. A snapshot begins it anew, every other error changes nothing.
func TestRemovedCount(t *testing.T) {
	wire := newTunnelEnv(t, func(int) attempt { return attempt{reject: exactAnswer()} }, time.Hour)
	_, exact := wire.c.stream(t.Context(), func() *gatewayv1.Heartbeat { return &gatewayv1.Heartbeat{} }, func(*gatewayv1.Heartbeat) {})
	require.True(t, noInstance(exact), "%v", exact)
	require.False(t, noInstance(exactAnswer()), "nobody on the wire said it")

	start := time.Now()
	at := start.Add
	down := connect.NewError(connect.CodeUnavailable, errors.New("503"))
	var s removedSince
	require.False(t, s.ended(down, false, at(0), time.Minute))
	require.False(t, s.ended(exact, false, at(time.Hour), time.Minute), "an hour of other errors before the first one does not count")
	require.False(t, s.ended(exact, false, at(time.Hour+59*time.Second), time.Minute))
	require.False(t, s.ended(down, false, at(time.Hour+61*time.Second), time.Minute), "another error never ends them")
	require.True(t, s.ended(exact, false, at(time.Hour+62*time.Second), time.Minute))
	require.False(t, s.ended(down, true, at(2*time.Hour), time.Minute), "a snapshot came")
	require.False(t, s.ended(exact, false, at(2*time.Hour+time.Second), time.Minute), "the count begins anew")
	require.False(t, s.ended(exact, true, at(3*time.Hour), time.Minute), "the open stream of a removed instance: the first answer")
	require.True(t, s.ended(exact, false, at(3*time.Hour+time.Minute), time.Minute))
}

// TestRemovedByServer: the positive control of TestNotRemoved, over the same link.
func TestRemovedByServer(t *testing.T) {
	e := newTunnelEnv(t, func(n int) attempt {
		if n == 0 {
			return attempt{snap: testSnap("v1"), closeWith: exactAnswer()}
		}
		return attempt{reject: exactAnswer()}
	}, time.Hour)
	n := e.removals(t)
	require.Eventually(t, func() bool { return n.Load() > 0 }, 5*time.Second, time.Millisecond)
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	require.GreaterOrEqual(t, time.Since(e.f.closes[0]), 150*time.Millisecond)
}

// TestNotRemoved: nothing but the exact answer says that the instance is removed, however
// long it lasts: answers of the server that has trouble, a broken network, and proxies, one
// with a certificate of the CA of the server included.
func TestNotRemoved(t *testing.T) {
	reject := func(code connect.Code, text string) func(*testing.T, *tunnelEnv) {
		return func(_ *testing.T, e *tunnelEnv) {
			e.f.plan = func(int) attempt { return attempt{reject: connect.NewError(code, errors.New(text))} }
		}
	}
	// to sends the link of the gateway to addr, which counts nothing: the log says that it tried
	to := func(addr func(t *testing.T, e *tunnelEnv) string) func(*testing.T, *tunnelEnv) {
		return func(t *testing.T, e *tunnelEnv) {
			t.Helper()
			e.c.st.TunnelURL = "https://" + addr(t, e)
			e.c.dial()
		}
	}
	proxy := func(start func(*testing.T, *tunnelEnv, *httptest.Server), status int) func(*testing.T, *tunnelEnv) {
		return to(func(t *testing.T, e *tunnelEnv) string {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "gateway instance does not exist", status) // the words alone do not do it
			}))
			srv.EnableHTTP2 = true
			start(t, e, srv)
			t.Cleanup(srv.Close)
			return srv.Listener.Addr().String()
		})
	}
	plain := func(_ *testing.T, _ *tunnelEnv, srv *httptest.Server) { srv.Start() }
	foreign := func(_ *testing.T, _ *tunnelEnv, srv *httptest.Server) { srv.StartTLS() }
	ours := func(t *testing.T, e *tunnelEnv, srv *httptest.Server) {
		t.Helper()
		cfg, err := e.f.ca.ServerTLS([]string{"127.0.0.1"})
		require.NoError(t, err)
		srv.TLS = cfg
		srv.StartTLS()
	}
	raw := func(serve func(net.Conn)) func(*testing.T, *tunnelEnv) {
		return to(func(t *testing.T, _ *tunnelEnv) string {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			require.NoError(t, err)
			t.Cleanup(func() { _ = ln.Close() })
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					go serve(c)
				}
			}()
			return ln.Addr().String()
		})
	}
	for name, fault := range map[string]func(*testing.T, *tunnelEnv){
		"database silent":     reject(connect.CodeDeadlineExceeded, "deadline exceeded"),
		"database refuses":    reject(connect.CodeUnavailable, "gateway authentication unavailable"),
		"server restarts":     reject(connect.CodeUnavailable, "shutdown"),
		"held installation":   reject(connect.CodeUnavailable, HeldText),
		"other certificate":   reject(connect.CodeUnauthenticated, "gateway is not authenticated"),
		"network closed":      raw(func(c net.Conn) { _ = c.Close() }),
		"no TLS":              raw(func(c net.Conn) { _, _ = io.WriteString(c, "no TLS here no TLS here"); _ = c.Close() }),
		"plain proxy 502":     proxy(plain, http.StatusBadGateway),
		"plain proxy 404":     proxy(plain, http.StatusNotFound),
		"plain proxy 401":     proxy(plain, http.StatusUnauthorized),
		"foreign certificate": proxy(foreign, http.StatusUnauthorized),
		"our CA, 502":         proxy(ours, http.StatusBadGateway),
		"our CA, 404":         proxy(ours, http.StatusNotFound),
		"our CA, 401":         proxy(ours, http.StatusUnauthorized),
	} {
		t.Run(name, func(t *testing.T) {
			e := newTunnelEnv(t, nil, time.Hour)
			fault(t, e)
			n := e.removals(t)
			time.Sleep(600 * time.Millisecond) // four times the limit
			require.Zero(t, n.Load(), e.log.String())
			require.Contains(t, e.log.String(), "tunnel: stream failed", "it has tried")
		})
	}
	t.Run("network silent", func(t *testing.T) {
		e := newTunnelEnv(t, nil, time.Hour)
		raw(func(c net.Conn) { _, _ = io.Copy(io.Discard, c) })(t, e)
		n := e.removals(t)
		time.Sleep(600 * time.Millisecond)
		require.Zero(t, n.Load(), "no answer is no answer")
	})
}
