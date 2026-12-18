package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// limits gives an http session the hour of HTTPIdleTimeout unless the
// resource sets its own idle timeout.
func TestHTTPIdleLimits(t *testing.T) {
	cfg := Config{IdleTimeout: 5 * time.Minute, MaxDuration: 8 * time.Hour}
	idle, _ := limits(Resource{}, KindHTTP, cfg)
	assert.Equal(t, HTTPIdleTimeout, idle)
	idle, _ = limits(Resource{IdleTimeout: 10 * time.Minute}, KindHTTP, cfg)
	assert.Equal(t, 10*time.Minute, idle)
	idle, _ = limits(Resource{}, KindTerminal, cfg)
	assert.Equal(t, 5*time.Minute, idle, "other kinds keep the gateway's value")
}

// A request keeps the session alive; without one the sweeper ends it idle_timeout.
func TestHTTPSessionIdle(t *testing.T) {
	e := newHTTPEnv(t)
	pol := e.f.Policy()
	for i := range pol.resources {
		if pol.resources[i].Name == "web" {
			pol.resources[i].IdleTimeout = 400 * time.Millisecond
		}
	}
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	_, done := e.run(t, s)
	c := e.p.active.countersOf(s.ID)
	require.NotNil(t, c)
	idleAfter := func(mark int64) time.Time { return c.started.Add(time.Duration(mark) + 400*time.Millisecond) }

	before := c.last.Load()
	require.Equal(t, http.StatusOK, getPath(s.HTTP.Handler, "/empty").Code) // no bytes: the request itself is activity
	after := c.last.Load()
	require.Greater(t, after, before, "the request marks the session's activity")
	at := idleAfter(before) // without the request the session would idle out now
	e.p.active.mu.Lock()
	idled := e.p.active.sessions[s.ID].idledOut(at)
	e.p.active.mu.Unlock()
	require.False(t, idled, "the session is not idle although a request came")
	e.p.active.expire(at)
	e.p.active.expire(idleAfter(after))
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the idle session did not end")
	}
	assert.Equal(t, []string{"idle_timeout"}, e.waitEnds(t, s.ID))
}

// waitEnds is the EndSession reasons of id once there is one.
func (e *httpEnv) waitEnds(t *testing.T, id uuid.UUID) []string {
	t.Helper()
	var got []string
	require.Eventually(t, func() bool {
		got = e.f.endsOf(id)
		return len(got) > 0
	}, 5*time.Second, 5*time.Millisecond)
	return got
}

func TestHTTPSessionEndReasons(t *testing.T) {
	for _, tc := range []struct {
		name   string
		end    func(e *httpEnv, id uuid.UUID, cancel func(error))
		reason string
	}{
		{"logout", func(_ *httpEnv, _ uuid.UUID, cancel func(error)) { cancel(ErrLogout) }, "logout"},
		{"app session ended", func(_ *httpEnv, _ uuid.UUID, cancel func(error)) { cancel(ErrAppSessionEnded) }, "access_revoked"},
		{"terminate", func(e *httpEnv, id uuid.UUID, _ func(error)) { e.p.active.Terminate(id, "terminated") }, "terminated"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newHTTPEnv(t)
			s, err := e.p.Open(t.Context(), e.req("web"))
			require.NoError(t, err)
			cancel, done := e.run(t, s)

			// a request in flight is canceled with the session
			var ended atomic.Bool
			started := make(chan struct{})
			go func() {
				close(started)
				w := httptest.NewRecorder()
				s.HTTP.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://web.apps.example.test/hang", nil))
				ended.Store(true)
			}()
			<-started
			begin := time.Now()
			tc.end(e, s.ID, cancel)
			require.Eventually(t, ended.Load, time.Second, 5*time.Millisecond)
			assert.Less(t, time.Since(begin), time.Second)
			<-done
			assert.Equal(t, []string{tc.reason}, e.waitEnds(t, s.ID))
		})
	}
}

// The handler is closed (its log written) before the end is spooled and the recording closed.
func TestHTTPHandlerClosedBeforeEnd(t *testing.T) {
	e := newHTTPEnv(t)
	theWebHandler.mu.Lock()
	theWebHandler.onClose = func() { e.f.with(func(f *fakeControl) { f.events = append(f.events, "handler-close") }) }
	theWebHandler.mu.Unlock()
	t.Cleanup(func() { theWebHandler.mu.Lock(); theWebHandler.onClose = nil; theWebHandler.mu.Unlock() })

	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	cancel, done := e.run(t, s)
	cancel(nil)
	<-done
	e.waitEnds(t, s.ID)
	var events []string
	e.f.with(func(f *fakeControl) { events = append(events, f.events...) })
	require.NotEmpty(t, events)
	assert.Equal(t, "handler-close", events[0], "the handler closes first")
	assert.Contains(t, events, "close", `"close" is the recording closed after the end was spooled`)
	assert.NotContains(t, events, "close-before-end")
}

// The traffic of a request counts in the session and the instance meters.
func TestHTTPSessionCountsBytes(t *testing.T) {
	e := newHTTPEnv(t)
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	e.run(t, s)
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "https://web.apps.example.test/", strings.NewReader("12345"))
	s.HTTP.Handler.ServeHTTP(w, r)
	c := e.p.active.countersOf(s.ID)
	require.NotNil(t, c)
	assert.EqualValues(t, 4, c.bytesDown.Load(), "pong")
	assert.Contains(t, e.metrics(t), `werbot_gateway_session_bytes_total{direction="down"} 4`)
}

// The request context carries the session's activity mark: Touch from a
// handler (an upgraded connection's frames) restarts the idle timeout; with
// no session behind the context it does nothing.
func TestHTTPRequestCarriesActivity(t *testing.T) {
	e := newHTTPEnv(t)
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	e.run(t, s)
	c := e.p.active.countersOf(s.ID)
	require.NotNil(t, c)

	var after int64
	theWebHandler.mu.Lock()
	theWebHandler.onServe = func(r *http.Request) {
		c.last.Store(0) // the request's own mark is behind us: activity only at the session's start
		Touch(r.Context())
		after = c.last.Load()
	}
	theWebHandler.mu.Unlock()
	t.Cleanup(func() { theWebHandler.mu.Lock(); theWebHandler.onServe = nil; theWebHandler.mu.Unlock() })

	assert.Equal(t, http.StatusOK, getPath(s.HTTP.Handler, "/empty").Code)
	assert.Positive(t, after, "Touch on the request's context marks the session's activity")

	assert.NotPanics(t, func() { Touch(t.Context()) })
	var n int
	Touch(WithActivity(t.Context(), func() { n++ }))
	assert.Equal(t, 1, n)
}
