package gateway

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// While the server is held a request to an application is answered with the reason, as a
// session of any other front is; without the hold an outage reads as before.
func TestHeldTextHTTPS(t *testing.T) {
	for name, lose := range map[string]func(e *httpsEnv){
		"no tunnel":   func(e *httpsEnv) { e.f.lose() },
		"no snapshot": func(e *httpsEnv) { e.f.lose(); e.f.setPolicy(nil) },
	} {
		t.Run(name, func(t *testing.T) {
			e := newHTTPSEnv(t, nil)
			resp, _ := e.get(t, "/", appToken)
			require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")
			started := e.startCalls()
			lose(e)
			for held, want := range map[bool]string{true: "werbot: " + heldText, false: "werbot: gateway is not ready, try again later"} {
				e.f.with(func(f *fakeControl) { f.held = held })
				resp, body := e.get(t, "/", "app-token-another")
				assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
				assert.Equal(t, want+"\n", body)
			}
			assert.Equal(t, started, e.startCalls())
		})
	}
}

// The open session of an application ends with the hold, and the next request reads why.
func TestHeldEndsAppSession(t *testing.T) {
	e := newHTTPSEnv(t, nil)
	resp, _ := e.get(t, "/", appToken)
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")
	e.f.with(func(f *fakeControl) { f.connected, f.held, f.downSince = false, true, time.Now().Add(-2*StaleAfter) })
	e.p.checkStale(time.Now())
	require.Eventually(t, func() bool { return len(e.endReasons()) == 1 }, 5*time.Second, time.Millisecond)
	assert.Equal(t, []string{"policy_stale"}, e.endReasons())
	resp, body := e.get(t, "/", appToken)
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
	assert.Equal(t, "werbot: "+heldText+"\n", body)
}

// A panic of an application's handler is an error in the log of the front. The front
// serves many sessions and knows no credential, so the session takes its own out.
func TestFrontPanicLogged(t *testing.T) {
	const secret = "s3cret-value" // of fakeControl
	for name, c := range map[string]struct {
		value any
		log   string // "": nothing
	}{
		"text":    {"no answer with " + secret, "no answer with [redacted]"},
		"error":   {errors.New("no answer with " + secret), "no answer with [redacted]"},
		"aborted": {http.ErrAbortHandler, ""},
	} {
		t.Run(name, func(t *testing.T) {
			e := newHTTPSEnv(t, nil)
			theWebHandler.mu.Lock()
			theWebHandler.onServe = func(r *http.Request) {
				if r.URL.Path == "/panic" {
					panic(c.value)
				}
			}
			theWebHandler.mu.Unlock()
			t.Cleanup(func() { theWebHandler.mu.Lock(); theWebHandler.onServe = nil; theWebHandler.mu.Unlock() })
			req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://web.apps.example.test/panic", nil)
			require.NoError(t, err)
			req.Header.Set("Cookie", "__Host-werbot_app="+appToken)
			resp, err := e.client().Do(req)
			if err == nil {
				_ = resp.Body.Close()
			}
			require.Error(t, err)
			resp2, _ := e.get(t, "/", appToken)
			require.Equal(t, http.StatusOK, resp2.StatusCode, "the session goes on")

			log := e.logs.String()
			assert.NotContains(t, log, secret)
			if c.log == "" {
				assert.NotContains(t, log, "panic")
				return
			}
			require.Eventually(t, func() bool { log = e.logs.String(); return len(log) > 0 }, 5*time.Second, time.Millisecond)
			assert.Contains(t, log, "level=ERROR")
			assert.Contains(t, log, c.log)
			assert.NotContains(t, log, secret)
		})
	}
}
