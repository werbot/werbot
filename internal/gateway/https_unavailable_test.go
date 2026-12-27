package gateway

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// certRPC is a server that has only the apps certificate.
type certRPC struct {
	gatewayv1connect.TunnelServiceClient
	cert *gatewayv1.GetGatewayTLSCertResponse
}

func (c certRPC) GetGatewayTLSCert(context.Context, *connect.Request[gatewayv1.GetGatewayTLSCertRequest]) (*connect.Response[gatewayv1.GetGatewayTLSCertResponse], error) {
	return connect.NewResponse(c.cert), nil
}

// idleListener has no connection until it is closed.
type idleListener struct {
	closed chan struct{}
	close  func()
}

func newIdleListener() idleListener {
	l := idleListener{closed: make(chan struct{})}
	l.close = sync.OnceFunc(func() { close(l.closed) })
	return l
}

func (l idleListener) Accept() (net.Conn, error) { <-l.closed; return nil, net.ErrClosed }
func (l idleListener) Close() error              { l.close(); return nil }
func (idleListener) Addr() net.Addr              { return &net.TCPAddr{} }

// newBubbleFront is the front on the pipeline of e for a bubble: requests go to its handler.
func newBubbleFront(t *testing.T, e *httpEnv) *httpsfront.Front {
	t.Helper()
	certPEM, keyPEM := testAppsPair(t)
	tc := &tunnelClient{callTimeout: time.Second}
	tc.conn.Store(&tunnelConn{rpc: certRPC{cert: &gatewayv1.GetGatewayTLSCertResponse{CertPem: certPEM, KeyPem: keyPEM,
		Domain: "apps.example.test", WebUrl: "https://werbot.example.test"}}})
	a := httpsApps{tc: tc, p: e.p}
	f := httpsfront.New(a, a, a.route, slog.New(slog.DiscardHandler))
	ctx, cancel := context.WithCancel(t.Context())
	served := make(chan error, 1)
	go func() { served <- f.Serve(ctx, e.p.stop, newIdleListener()) }()
	t.Cleanup(func() {
		cancel()
		e.p.drain(0)
		require.NoError(t, <-served)
	})
	synctest.Wait()
	return f
}

// visit is a navigation of the browser with the cookie of appToken.
func visit(t *testing.T, f *httpsfront.Front) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "https://web.apps.example.test/", nil)
	r.Header.Set("Accept", "text/html")
	r.Header.Set("Cookie", httpsfront.CookieName+"="+appToken)
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	return w
}

// TestFrontCheckUnavailable: a server that has no time for a check of an application session,
// over a tunnel that works, says nothing about it. Nobody is signed out: the cookie and the
// session stay, there is no denial, and the next check that passes lets the user go on. Nobody
// gets longer access either: once the last check that passed is CheckTTL old, which is less
// than the StaleAfter of a tunnel that is lost, no request reaches the application.
func TestFrontCheckUnavailable(t *testing.T) {
	require.LessOrEqual(t, httpsfront.CheckTTL, StaleAfter)
	synctest.Test(t, func(t *testing.T) {
		e := newHTTPEnv(t)
		check := func(err error) {
			e.ctl.am.Lock()
			defer e.ctl.am.Unlock()
			e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
				if err != nil {
					return AppSession{}, err
				}
				return AppSession{ID: e.appID, User: e.f.user, ResourceID: e.webID}, nil
			}
		}
		f := newBubbleFront(t, e)
		busy := connect.NewError(connect.CodeUnavailable, errors.New("too many calls of this kind at the moment"))
		notNow := func(res *httptest.ResponseRecorder, msg string) {
			t.Helper()
			require.Equal(t, http.StatusServiceUnavailable, res.Code, msg)
			require.Empty(t, res.Header().Values("Set-Cookie"), "%s: the cookie stays", msg)
		}

		check(busy)
		notNow(visit(t, f), "an open")
		check(nil)
		require.Equal(t, http.StatusOK, visit(t, f).Code)
		passed := time.Now()

		check(busy)
		for time.Since(passed) < httpsfront.CheckTTL {
			require.Equal(t, http.StatusOK, visit(t, f).Code, "%s after the last check", time.Since(passed))
			time.Sleep(time.Second)
		}
		for time.Since(passed) < 2*StaleAfter {
			notNow(visit(t, f), time.Since(passed).String()+" after the last check")
			time.Sleep(time.Second)
		}
		check(nil)
		require.Equal(t, http.StatusOK, visit(t, f).Code, "the same cookie later")
		assert.Len(t, e.ctl.started, 1, "one session all the time")
		e.f.with(func(f *fakeControl) { assert.Empty(t, f.ends) })
		assert.Empty(t, e.p.denials.take())
	})
}
