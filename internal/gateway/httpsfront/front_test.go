package httpsfront

import (
	"crypto/tls"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// appCookie is the session cookie of a redeemed app token.
func appCookie(token string) string { return CookieName + "=" + token }

func TestUnknownHost(t *testing.T) {
	e := newEnv(t, nil)
	resp, body := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the routed app")
	assert.Equal(t, "app grafana", body)
	resp, _ = e.get(t, appURL+"/", "Host", "GRAFANA."+domain+":443", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "the port and the case of the host do not matter")

	for _, host := range []string{"other." + domain, "a.grafana." + domain, domain, "grafana.example.test", "grafana." + domain + ".example.test", "." + domain, "grafana"} {
		resp, body := e.get(t, appURL+"/", "Host", host, "Cookie", appCookie("app-token-1"))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, host)
		assert.Equal(t, "werbot: unknown application\n", body, host)
	}
	opens, _, calls := e.sessions.snapshot()
	assert.Len(t, opens, 1, "an unknown host opens no session")
	assert.Equal(t, 2, calls)
	e.mu.Lock()
	defer e.mu.Unlock()
	assert.Equal(t, []string{"grafana", "grafana", "other"}, e.asked, "only one label under the domain is routed")
}

func TestServiceNamespaceNotProxied(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/.werbotx", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: a path outside the namespace reaches the app")
	for _, path := range []string{"/.werbot/anything", "/.werbot/", "/.werbot", "//.werbot/login/../x", "/a/../.werbot/x"} {
		resp, _ := e.get(t, appURL+path, "Cookie", appCookie("app-token-1"))
		assert.Equal(t, http.StatusNotFound, resp.StatusCode, path)
	}
	_, _, calls := e.sessions.snapshot()
	assert.Equal(t, 1, calls, "the service namespace never reaches the app")
}

// TestOneSessionPerToken: the requests of one token share one gateway
// session, opened once even when they come together; the same token on
// another application gets its own open (which the server refuses for a
// token of another resource).
func TestOneSessionPerToken(t *testing.T) {
	e := newEnv(t, nil)
	e.sessions.gate = make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			resp, _ := e.get(t, appURL+"/x", "Cookie", appCookie("app-token-1"))
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
	close(e.sessions.gate)
	wg.Wait()
	resp, _ := e.get(t, appURL+"/y", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	opens, _, calls := e.sessions.snapshot()
	assert.Equal(t, []string{"grafana app-token-1"}, opens)
	assert.Equal(t, 9, calls)

	resp, _ = e.get(t, "https://wiki."+domain+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	opens, _, _ = e.sessions.snapshot()
	assert.Equal(t, []string{"grafana app-token-1", "wiki app-token-1"}, opens, "another application never reuses the session")

	// a session that ended is opened again on the next request
	e.sessions.endAll(ErrLogout)
	resp, _ = e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	opens, _, _ = e.sessions.snapshot()
	assert.Len(t, opens, 3)
	e.front.liveMu.Lock()
	defer e.front.liveMu.Unlock()
	assert.Len(t, e.front.live, 1, "the sessions that ended are forgotten")
}

// TestOpenRefusals: a token the gateway refuses gets 403 and no session is
// kept; a session that started without a handler is ended and answers 503.
func TestOpenRefusals(t *testing.T) {
	e := newEnv(t, nil)
	resp, body := e.get(t, appURL+"/", "Cookie", appCookie("forged"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Equal(t, "werbot: access denied\n", body)
	resp, _ = e.get(t, appURL+"/", "Cookie", appCookie("forged"))
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	opens, _, _ := e.sessions.snapshot()
	assert.Len(t, opens, 2, "a refused open is not kept")

	e.sessions.noStart = true
	resp, body = e.get(t, appURL+"/", "Cookie", appCookie("app-token-2"))
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "werbot: gateway is not ready, try again later\n", body)
	_, ends, calls := e.sessions.snapshot()
	assert.Equal(t, []error{ErrNotReady}, ends, "the session without a handler is ended")
	assert.Zero(t, calls)
}

// TestOpenAppSessionEnded: a token whose app session the server no longer
// has (logged out, terminated, expired) gets its cookie deleted; a
// navigation goes to the login, any other request gets 401. A token the
// gateway refuses for another reason still gets 403 (TestOpenRefusals).
func TestOpenAppSessionEnded(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/x", "Cookie", appCookie("app-token-1"), "Accept", html)
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: a live app session")

	resp, _ = e.get(t, appURL+"/x?y=1", "Cookie", appCookie("ended-1"), "Accept", html)
	assert.Equal(t, http.StatusFound, resp.StatusCode)
	assert.Equal(t, "/.werbot/login?next=%2Fx%3Fy%3D1", resp.Header.Get("Location"))
	assert.Equal(t, -1, cookieOf(t, resp, CookieName).MaxAge, "the cookie is deleted")

	resp, body := e.get(t, appURL+"/x", "Cookie", appCookie("ended-1"))
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, "werbot: authentication required\n", body)
	assert.Equal(t, -1, cookieOf(t, resp, CookieName).MaxAge)
	_, ends, calls := e.sessions.snapshot()
	assert.Empty(t, ends)
	assert.Equal(t, 1, calls, "an ended app session never reaches the app")
}

// TestServeWithoutCertificate: a front with no certificate loaded answers
// 503 and reaches no session.
func TestServeWithoutCertificate(t *testing.T) {
	s := &fakeSessions{}
	f := New(&fakeControl{}, s, func(string) (Route, error) { return grafana, nil }, slog.New(slog.DiscardHandler))
	r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, appURL+"/", nil)
	r.Header.Set("Cookie", appCookie("app-token-1"))
	w := httptest.NewRecorder()
	f.ServeHTTP(w, r)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, ErrNotReady.Error()+"\n", w.Body.String())
	opens, _, _ := s.snapshot()
	assert.Empty(t, opens)
}

// TestHeaderLimit: request headers over the 64 KiB limit (net/http adds a
// few KiB of read slop) get 431 over HTTP/1.1 and a refused request over
// HTTP/2; neither reaches the app.
func TestHeaderLimit(t *testing.T) {
	e := newEnv(t, nil)
	h1 := e.client()
	h1.Transport.(*http.Transport).ForceAttemptHTTP2 = false
	send := func(c *http.Client, size int) (int, error) {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, appURL+"/", nil)
		require.NoError(t, err)
		req.Header.Set("Cookie", appCookie("app-token-1"))
		req.Header.Set("X-Big", strings.Repeat("a", size))
		resp, err := c.Do(req)
		if err != nil {
			return 0, err
		}
		_ = resp.Body.Close()
		return resp.StatusCode, nil
	}
	code, err := send(h1, 32<<10)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, code, "positive control: headers under the limit")
	code, err = send(h1, 80<<10)
	require.NoError(t, err)
	assert.Equal(t, http.StatusRequestHeaderFieldsTooLarge, code)
	_, err = send(e.client(), 80<<10)
	require.Error(t, err, "HTTP/2 refuses the request")
	_, _, calls := e.sessions.snapshot()
	assert.Equal(t, 1, calls)
}

// TestNoSnapshotNotReady: a pool without a policy snapshot answers 503, not
// an unknown application.
func TestNoSnapshotNotReady(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the routed app")
	e.mu.Lock()
	e.unready = ErrNotReady
	e.mu.Unlock()
	resp, body := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "werbot: gateway is not ready, try again later\n", body)
}

// TestStopClosesStuckRequests: after the stop the front waits for running
// requests only until its stop context ends; then it closes them, even one
// whose client stopped reading.
func TestStopClosesStuckRequests(t *testing.T) {
	e := newEnv(t, nil)
	flooding := make(chan struct{})
	e.sessions.mu.Lock()
	e.sessions.flooding = flooding
	e.sessions.mu.Unlock()
	c, err := tls.Dial("tcp", e.addr, &tls.Config{ServerName: "grafana." + domain, RootCAs: e.ca.pool, NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS12})
	require.NoError(t, err)
	defer c.Close()
	_, err = io.WriteString(c, "GET /flood HTTP/1.1\r\nHost: grafana."+domain+"\r\nCookie: "+appCookie("app-token-1")+"\r\n\r\n")
	require.NoError(t, err)
	<-flooding // the client never reads

	e.stop()
	select {
	case <-e.done:
		t.Fatal("positive control: the stop waits for a running request")
	case <-time.After(200 * time.Millisecond):
	}
	e.stopAll()
	select {
	case err := <-e.done:
		require.NoError(t, err)
		e.done = closedErr()
	case <-time.After(5 * time.Second):
		t.Fatal("a client that stopped reading holds the front")
	}
}
