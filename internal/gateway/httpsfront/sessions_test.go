package httpsfront

import (
	"context"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func (e *env) checks() int {
	all, _, _ := e.ctl.counts()
	return all
}

// TestSessionCache: a live session is checked on the server again only once
// half of CheckTTL passed since the start of its open or last check; an app
// session the server no longer has ends it, deletes the cookie and sends
// the browser to the login.
func TestSessionCache(t *testing.T) {
	e := newEnv(t, nil)
	for range 5 {
		resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
		require.Equal(t, http.StatusOK, resp.StatusCode)
		e.clock.add(CheckTTL / 10)
	}
	assert.Zero(t, e.checks(), "the open checked the session: no check within half of CheckTTL")
	for range 2 {
		resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	require.Eventually(t, func() bool { return e.checks() == 1 }, 5*time.Second, time.Millisecond, "a check ahead of time")
	e.clock.add(CheckTTL)
	for range 2 {
		resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
		require.Equal(t, http.StatusOK, resp.StatusCode)
	}
	assert.Equal(t, 2, e.checks(), "one check after CheckTTL")

	e.ctl.set(func(c *fakeControl) { c.checkErr = ErrAppSessionEnded })
	e.clock.add(CheckTTL)
	resp, _ := e.get(t, appURL+"/d", "Cookie", appCookie("app-token-1"), "Accept", html)
	require.Equal(t, http.StatusFound, resp.StatusCode, "an ended app session sends the browser to the login")
	assert.Equal(t, "/.werbot/login?next=%2Fd", resp.Header.Get("Location"))
	assert.Equal(t, -1, cookieOf(t, resp, CookieName).MaxAge, "the cookie is deleted")
	_, ends, calls := e.sessions.snapshot()
	assert.Equal(t, []error{ErrAppSessionEnded}, ends)
	assert.Equal(t, 9, calls, "the refused request never reaches the app")

	resp, _ = e.get(t, appURL+"/d", "Cookie", appCookie("app-token-2"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	e.clock.add(CheckTTL)
	resp, body := e.get(t, appURL+"/d", "Cookie", appCookie("app-token-2"))
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "an API client gets 401")
	assert.Equal(t, "werbot: authentication required\n", body)
	assert.Equal(t, -1, cookieOf(t, resp, CookieName).MaxAge)
}

// TestRecheckDenied: a check the server refuses for any reason other than
// an ended app session ends the session and answers 403 (fail-closed); the
// cookie stays, a navigation does not go to the login.
func TestRecheckDenied(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")

	e.ctl.set(func(c *fakeControl) { c.checkErr = ErrDenied })
	e.clock.add(CheckTTL)
	resp, body := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"), "Accept", html)
	assert.Equal(t, http.StatusForbidden, resp.StatusCode)
	assert.Equal(t, "werbot: access denied\n", body)
	assert.Empty(t, resp.Header.Values("Set-Cookie"), "the cookie stays")
	_, ends, calls := e.sessions.snapshot()
	assert.Equal(t, []error{ErrDenied}, ends, "the session ends")
	assert.Equal(t, 1, calls, "the refused request never reaches the app")
}

// TestSessionCacheOutage: a check that cannot reach the server answers 503
// and keeps the session; the next request checks again.
func TestSessionCacheOutage(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	e.ctl.set(func(c *fakeControl) { c.checkErr = ErrNotReady })
	e.clock.add(CheckTTL)
	resp, body := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "werbot: gateway is not ready, try again later\n", body)

	e.ctl.set(func(c *fakeControl) { c.checkErr = nil })
	resp, _ = e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)
	opens, ends, _ := e.sessions.snapshot()
	assert.Len(t, opens, 1, "the session outlived the outage")
	assert.Empty(t, ends)
	assert.Equal(t, 2, e.checks())
}

// TestSessionCacheOneCheck: the requests of a token that find its check due
// share one check on the server; a request whose client goes away stops
// waiting for it.
func TestSessionCacheOneCheck(t *testing.T) {
	e := newEnv(t, nil)
	resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode)

	gate := make(chan struct{})
	e.ctl.set(func(c *fakeControl) { c.checkGate, c.checkErr = gate, ErrNotReady })
	e.clock.add(CheckTTL)
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			resp, _ := e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
		})
	}
	require.Eventually(t, func() bool { return e.checks() == 1 }, 5*time.Second, time.Millisecond)

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, appURL+"/", nil)
	require.NoError(t, err)
	req.Header.Set("Cookie", appCookie("app-token-1"))
	gone, err := e.client().Do(req)
	if err == nil {
		_ = gone.Body.Close()
	}
	require.Error(t, err, "the client gave up while the check runs")

	close(gate)
	wg.Wait()
	assert.Equal(t, 1, e.checks(), "one check for every waiting request")
	e.ctl.set(func(c *fakeControl) { c.checkGate, c.checkErr = nil, nil })
	resp, _ = e.get(t, appURL+"/", "Cookie", appCookie("app-token-1"))
	require.Equal(t, http.StatusOK, resp.StatusCode, "the next request checks again")
	assert.Equal(t, 2, e.checks())
}

// TestRecheckHonoursContext: a request waiting for a check in progress
// stops waiting when its own context ends.
func TestRecheckHonoursContext(t *testing.T) {
	gate := make(chan struct{})
	time.AfterFunc(2*time.Second, func() { close(gate) }) // a waiter that ignores its context waits this long
	f := New(&fakeControl{checkGate: gate}, &fakeSessions{}, nil, slog.New(slog.DiscardHandler))
	f.base = t.Context()
	e := &entry{ready: make(chan struct{})}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	err := f.recheck(ctx, e, [32]byte{}, netip.Addr{})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), time.Second)
}
