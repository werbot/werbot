package httpsfront

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Wherever the front answers that the gateway is not ready, a refusal with words of its
// own is answered with them. It stays an outage: no session, code or cookie is lost.
func TestNotReadyWords(t *testing.T) {
	const why = NotReadyError("the reason of the server")
	cookie := []string{"Cookie", appCookie("app-token-1")}
	for name, ask := range map[string]func(t *testing.T, e *env) (answer, string){
		"route": func(t *testing.T, e *env) (answer, string) {
			e.mu.Lock()
			e.unready = why
			e.mu.Unlock()
			return e.get(t, appURL+"/", cookie...)
		},
		"open": func(t *testing.T, e *env) (answer, string) {
			e.sessions.mu.Lock()
			e.sessions.openErr = why
			e.sessions.mu.Unlock()
			return e.get(t, appURL+"/", "Cookie", appCookie("app-token-2"))
		},
		"check of a live session": func(t *testing.T, e *env) (answer, string) {
			e.ctl.set(func(c *fakeControl) { c.checkErr = why })
			e.clock.add(CheckTTL)
			return e.get(t, appURL+"/", cookie...)
		},
		"access token": func(t *testing.T, e *env) (answer, string) {
			e.ctl.set(func(c *fakeControl) { c.redeemErr = why })
			return e.get(t, appURL+"/", TokenHeader, "app-token-2")
		},
		"callback": func(t *testing.T, e *env) (answer, string) {
			state := e.login(t)
			e.issue("c1", state)
			e.ctl.set(func(c *fakeControl) { c.redeemErr = why })
			return e.get(t, appURL+"/.werbot/callback?code=c1", "Cookie", state)
		},
		"logout": func(t *testing.T, e *env) (answer, string) {
			e.ctl.set(func(c *fakeControl) { c.revokeErr = why })
			return e.get(t, appURL+"/.werbot/logout", cookie...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t, nil)
			resp, _ := e.get(t, appURL+"/", cookie...)
			require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the app answers")
			resp, body := ask(t, e)
			assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
			assert.Equal(t, "werbot: the reason of the server\n", body)
			assert.Empty(t, resp.Header.Values("Set-Cookie"))
			_, ends, _ := e.sessions.snapshot()
			assert.Empty(t, ends, "the live session goes on")
		})
	}
}
