package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readyClosed reports whether <-Ready returns within the deadline.
func readyClosed(t *testing.T, s *Session) bool {
	t.Helper()
	select {
	case <-s.HTTP.Ready:
		return true
	case <-time.After(2 * time.Second):
		return false
	}
}

// A front waiting on Ready must not wait forever when the handler panics or
// a session gate ends the session before Serve.
func TestHTTPReadyClosesOnEveryExit(t *testing.T) {
	t.Run("handler panic", func(t *testing.T) {
		e := newHTTPEnv(t)
		theWebHandler.panics.Store(true)
		t.Cleanup(func() { theWebHandler.panics.Store(false) })
		s, err := e.p.Open(t.Context(), e.req("web"))
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- e.p.Run(t.Context(), s, webConn{h: theWebHandler}) }()
		require.True(t, readyClosed(t, s), "Ready closes")
		assert.Nil(t, s.HTTP.Handler)
		require.ErrorIs(t, <-done, errConnectorPanic)
	})
	t.Run("gate refusal", func(t *testing.T) {
		e := newHTTPEnv(t)
		s, err := e.p.Open(t.Context(), e.req("web"))
		require.NoError(t, err)
		g := newGateRun(t.Context(), 1, true)
		g.holdIdle = func() func() { return func() {} }
		g.refused = &GateError{Text: "moderation required"} // the gate refused the session before Serve
		s.gate = g
		done := make(chan error, 1)
		go func() { done <- e.p.Run(t.Context(), s, webConn{h: theWebHandler}) }()
		require.True(t, readyClosed(t, s), "Ready closes when the gate refuses")
		assert.Nil(t, s.HTTP.Handler)
		<-done
	})
}

// A request that comes after the session ended is refused 503, not served.
func TestHTTPRequestAfterSessionEnd(t *testing.T) {
	e := newHTTPEnv(t)
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err)
	cancel, done := e.run(t, s)
	require.Equal(t, http.StatusOK, getPath(s.HTTP.Handler, "/").Code, "served while the session lives")
	cancel(nil)
	<-done
	w := httptest.NewRecorder()
	s.HTTP.Handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "https://web.apps.example.test/", nil))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.NotContains(t, w.Body.String(), "pong")
	assert.Equal(t, []string{"gateway"}, w.Header()["Werbot-Answer"], "the gateway's own answer")
}

// Only an app-session identity opens an http session.
func TestOpenHTTPIdentityMethod(t *testing.T) {
	e := newHTTPEnv(t)
	s, err := e.p.Open(t.Context(), e.req("web"))
	require.NoError(t, err, "the app-session identity opens it")
	e.p.abort(s)
	calls := len(e.ctl.hashes)
	for _, m := range []string{"ssh-key", "web-ticket", ""} {
		r := e.req("web")
		r.Identity.Method = m
		_, err := e.p.Open(t.Context(), r)
		require.ErrorIs(t, err, ErrDenied, m)
	}
	assert.Len(t, e.ctl.hashes, calls, "the server is not asked")
}
