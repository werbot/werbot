package httpsfront

import (
	"log/slog"
	"net/http"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWerbotToken: a Werbot-Token is redeemed once for the parallel first
// requests of one application and then works like the cookie; the header
// never reaches the app; a token the server refuses gets 401.
func TestWerbotToken(t *testing.T) {
	e := newEnv(t, nil)
	e.sessions.gate = make(chan struct{})
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			resp, _ := e.get(t, appURL+"/x", TokenHeader, "app-token-cli")
			assert.Equal(t, http.StatusOK, resp.StatusCode)
		})
	}
	close(e.sessions.gate)
	wg.Wait()
	resp, _ := e.get(t, appURL+"/y", TokenHeader, "app-token-cli")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	redeems := e.ctl.redeemed()
	require.Len(t, redeems, 1, "one redeem for the parallel first requests")
	assert.Equal(t, Redeem{AccessToken: "app-token-cli", ResourceID: grafana.ResourceID, ClientIP: redeems[0].ClientIP}, redeems[0]) //nolint:gosec // test token
	opens, _, calls := e.sessions.snapshot()
	assert.Equal(t, []string{"grafana app-token-cli"}, opens)
	assert.Equal(t, 3, calls)
	e.sessions.mu.Lock()
	for _, h := range e.sessions.headers {
		assert.Empty(t, h.Get(TokenHeader), "the token never reaches the app")
	}
	e.sessions.mu.Unlock()

	resp, _ = e.get(t, appURL+"/z", "Cookie", appCookie("app-token-1"), TokenHeader, "app-token-cli")
	require.Equal(t, http.StatusOK, resp.StatusCode, "the cookie wins over the header")
	assert.Len(t, e.ctl.redeemed(), 1, "a request with the cookie redeems nothing")
	e.sessions.mu.Lock()
	for _, h := range e.sessions.headers {
		assert.Empty(t, h.Get(TokenHeader), "the token never reaches the app")
	}
	e.sessions.mu.Unlock()

	resp, body := e.get(t, appURL+"/", TokenHeader, "forged")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	assert.Equal(t, "werbot: authentication required\n", body)
	e.ctl.set(func(c *fakeControl) { c.redeemErr = ErrNotReady })
	resp, _ = e.get(t, appURL+"/", TokenHeader, "app-token-other")
	assert.Equal(t, http.StatusServiceUnavailable, resp.StatusCode, "a server outage is not a refusal")
}

// TestBearerAppTokenHook: an application whose connector accepts a bearer
// app token takes Authorization: Bearer like the cookie and keeps it from
// the app; any other application does not count it as a token.
func TestBearerAppTokenHook(t *testing.T) {
	e := newEnv(t, nil)
	resp, body := e.get(t, "https://api."+domain+"/", "Authorization", "Bearer app-token-1")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, "app api", body)
	e.sessions.mu.Lock()
	assert.Empty(t, e.sessions.headers[0].Get("Authorization"), "the token never reaches the app")
	e.sessions.mu.Unlock()

	resp, body = e.get(t, appURL+"/", "Authorization", "Bearer app-token-1")
	assert.Equal(t, http.StatusUnauthorized, resp.StatusCode, "the site connector takes no bearer token")
	assert.Equal(t, "werbot: authentication required\n", body)
	opens, _, _ := e.sessions.snapshot()
	assert.Equal(t, []string{"api app-token-1"}, opens)
}

// TestTokensNeverLogged: a Werbot-Token and a bearer token, accepted,
// refused or met by an outage, appear in no log line.
func TestTokensNeverLogged(t *testing.T) {
	logs := &syncBuffer{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newEnv(t, slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))

	resp, _ := e.get(t, appURL+"/", TokenHeader, "app-token-secret-ok")
	require.Equal(t, http.StatusOK, resp.StatusCode, "positive control: the token works")
	resp, _ = e.get(t, appURL+"/", TokenHeader, "secret-refused")
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	resp, _ = e.get(t, "https://api."+domain+"/", "Authorization", "Bearer app-token-secret-bearer")
	require.Equal(t, http.StatusOK, resp.StatusCode)
	e.ctl.set(func(c *fakeControl) { c.redeemErr = ErrNotReady })
	resp, _ = e.get(t, appURL+"/", TokenHeader, "app-token-secret-outage")
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)

	for _, secret := range []string{"secret-ok", "secret-refused", "secret-bearer", "secret-outage"} {
		assert.NotContains(t, logs.String(), secret)
	}
}
