package gateway

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/gen/gateway/v1/gatewayv1connect"
	"github.com/werbot/werbot/internal/gateway/httpsfront"
)

// httpsEnv is the https front on the pipeline of an httpEnv: its resource
// "web" is the application https://web.apps.example.test.
type httpsEnv struct {
	*httpEnv
	tun    *appsTunnel // the tunnel newHTTPSEnv made; nil for one of the test
	addr   string
	roots  *x509.CertPool
	logs   *syncBuffer
	cancel context.CancelFunc // stops the front
	done   <-chan error
}

// newHTTPSEnv serves the front with the tunnel tun; nil: one that serves
// the apps certificate.
func newHTTPSEnv(t *testing.T, tun gatewayv1connect.TunnelServiceHandler) *httpsEnv {
	t.Helper()
	certPEM, keyPEM := testAppsPair(t)
	e := &httpsEnv{httpEnv: newHTTPEnv(t), roots: x509.NewCertPool(), logs: &syncBuffer{}}
	if tun == nil {
		e.tun = &appsTunnel{tls: &gatewayv1.GetGatewayTLSCertResponse{CertPem: certPEM, KeyPem: keyPEM,
			Domain: "apps.example.test", WebUrl: "https://werbot.example.test"}}
		tun = e.tun
	}
	block, _ := pem.Decode([]byte(certPEM))
	leaf, err := x509.ParseCertificate(block.Bytes)
	require.NoError(t, err)
	e.roots.AddCert(leaf)
	ln := listenLocal(t)
	e.addr = ln.Addr().String()
	ctx, cancel := context.WithCancel(context.WithoutCancel(t.Context()))
	e.cancel, e.done = cancel, serveHTTPS(ctx, ln, newAgentTunnel(t, tun), e.p, slog.New(slog.NewTextHandler(e.logs, nil)))
	t.Cleanup(func() {
		cancel()
		e.p.drain(0)
		require.NoError(t, <-e.done)
	})
	return e
}

// frontAnswer is a response of the front whose body is read and closed.
type frontAnswer struct {
	StatusCode int
	Header     http.Header
}

// get sends a GET of path on the application web with the app cookie token
// ("" none) and returns the answer and its body.
func (e *httpsEnv) get(t *testing.T, path, token string) (frontAnswer, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://web.apps.example.test"+path, nil)
	require.NoError(t, err)
	if token != "" {
		req.Header.Set("Cookie", httpsfront.CookieName+"="+token)
	}
	resp, err := e.client().Do(req)
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return frontAnswer{StatusCode: resp.StatusCode, Header: resp.Header}, string(b)
}

// client is a browser of the front: it trusts the apps certificate, dials
// the front for every host and follows no redirect.
func (e *httpsEnv) client() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{RootCAs: e.roots, MinVersion: tls.VersionTLS12},
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, "tcp", e.addr)
			},
			ForceAttemptHTTP2: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// endReasons are the end reasons of every session the pipeline ended.
func (e *httpsEnv) endReasons() []string {
	var out []string
	e.f.with(func(f *fakeControl) {
		for _, c := range f.ends {
			out = append(out, c.reason)
		}
	})
	return out
}

// TestLogout: the session of an app cookie ends with reason logout; the
// cookie is deleted and the browser goes back to Werbot.
func TestLogout(t *testing.T) {
	e := newHTTPSEnv(t, nil)
	resp, body := e.get(t, "/", appToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")
	require.Equal(t, "pong", body)

	resp, _ = e.get(t, "/.werbot/logout", appToken)
	require.Equal(t, http.StatusSeeOther, resp.StatusCode)
	assert.Equal(t, "https://werbot.example.test/", resp.Header.Get("Location"))
	assert.Contains(t, resp.Header.Get("Set-Cookie"), "Max-Age=0")
	require.Eventually(t, func() bool { return len(e.endReasons()) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"logout"}, e.endReasons())
}

// TestFrontFailClosed: an unreachable server, a full gateway and a policy
// that denies the application each refuse the request before the app.
func TestFrontFailClosed(t *testing.T) {
	e := newHTTPSEnv(t, nil)
	e.p.cfg.MaxSessions = 1 // before the first request: the live session of appToken fills the gateway
	resp, _ := e.get(t, "/", appToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")

	check := e.ctl.check
	e.ctl.am.Lock()
	e.ctl.check = func([32]byte, netip.Addr) (AppSession, error) {
		return AppSession{}, connect.NewError(connect.CodeUnavailable, nil)
	}
	e.ctl.am.Unlock()
	resp, body := e.get(t, "/", "app-token-unreachable")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "werbot: gateway is not ready, try again later\n", body)
	e.ctl.am.Lock()
	e.ctl.check = check
	e.ctl.am.Unlock()

	resp, body = e.get(t, "/", "app-token-busy")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "werbot: gateway is busy, try again later\n", body)
}

// TestFrontPolicyDenied: an application the policy forbids answers 403.
func TestFrontPolicyDenied(t *testing.T) {
	e := newHTTPSEnv(t, nil)
	e.f.setPolicy(compileTest(t, e.m, pipePolicies+`
forbid (principal, action, resource == Werbot::Resource::"rweb");`, nil, res{"rweb", "web", "webapp"}))
	resp, body := e.get(t, "/", appToken)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Equal(t, "werbot: access denied\n", body)
}

// TestFrontDrain: on stop the front refuses new connections at once; the
// live session ends with gateway_shutdown and its request with it.
func TestFrontDrain(t *testing.T) {
	e := newHTTPSEnv(t, nil)
	resp, _ := e.get(t, "/", appToken)
	require.Equal(t, http.StatusOK, resp.StatusCode)
	started, hung := make(chan struct{}), make(chan struct{})
	theWebHandler.mu.Lock()
	theWebHandler.onServe = func(r *http.Request) {
		if r.URL.Path == "/hang" {
			close(started)
		}
	}
	theWebHandler.mu.Unlock()
	t.Cleanup(func() { theWebHandler.mu.Lock(); theWebHandler.onServe = nil; theWebHandler.mu.Unlock() })
	go func() {
		defer close(hung)
		req, _ := http.NewRequestWithContext(context.WithoutCancel(t.Context()), http.MethodGet, "https://web.apps.example.test/hang", nil)
		req.Header.Set("Cookie", httpsfront.CookieName+"="+appToken)
		if resp, err := e.client().Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started

	e.cancel()
	require.Eventually(t, func() bool {
		c, err := net.DialTimeout("tcp", e.addr, time.Second)
		if err == nil {
			_ = c.Close()
		}
		return err != nil
	}, 5*time.Second, 10*time.Millisecond, "new connections are refused")
	select {
	case <-hung:
		t.Fatal("the stop cut a running request before the drain")
	default:
	}
	e.p.drain(0)
	select {
	case <-hung:
	case <-time.After(5 * time.Second):
		t.Fatal("the request outlived its session")
	}
	require.Eventually(t, func() bool { return len(e.endReasons()) == 1 }, 5*time.Second, 5*time.Millisecond)
	assert.Equal(t, []string{"gateway_shutdown"}, e.endReasons())
	require.NoError(t, <-e.done)
	e.done = closedErr()
}

// closedErr is a channel that gives nil.
func closedErr() <-chan error {
	c := make(chan error, 1)
	c <- nil
	return c
}

// unimplementedTunnel serves no app call: a server older than the gateway.
type unimplementedTunnel struct {
	gatewayv1connect.UnimplementedTunnelServiceHandler
}

// TestHTTPSServerWithoutApps: a server that does not serve the apps
// certificate leaves the front without one: handshakes fail, and one line
// tells the operator to upgrade the server.
func TestHTTPSServerWithoutApps(t *testing.T) {
	e := newHTTPSEnv(t, unimplementedTunnel{})
	d := tls.Dialer{Config: &tls.Config{ServerName: "web.apps.example.test", RootCAs: e.roots, MinVersion: tls.VersionTLS12}}
	_, err := d.DialContext(t.Context(), "tcp", e.addr)
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(e.logs.String(), "level=WARN"))
	assert.Contains(t, e.logs.String(), "upgrade the server")
}
