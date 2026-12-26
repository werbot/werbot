//go:build unix

package app

import (
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gossh "golang.org/x/crypto/ssh"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestE2EDatabaseAway: a server without its database lets nobody in, whoever they are: it
// tells a browser, the CLI and an SSH client to try again, and calls no sign-in a bad one.
// With the database back the same cookie, tokens, key and certificate work.
func TestE2EDatabaseAway(t *testing.T) {
	s := startStack(t)
	srv := s.sshReady(t, "srv")
	home, cli := s.cliLogin(t, false)
	cert, err := cli.Signer(t.Context(), home)
	require.NoError(t, err)
	w := dialWS(t, s, "/api/terminal?resource=srv&cols=100&rows=30")
	w.send("echo hi\r")
	w.expect("echo hi")
	sid := s.liveSession(t, "web", srv).String()
	require.NoError(t, w.conn.CloseNow())
	require.Eventually(t, func() bool {
		return s.count(t, "SELECT count(*) FROM session WHERE id = $1 AND ended_at IS NOT NULL", sid) == 1
	}, wsWait, 50*time.Millisecond)

	browser := s.aliceHTTP(t)
	status := func(hc *http.Client, path string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.url+path, nil)
		require.NoError(t, err)
		req.Header.Set("Origin", s.url)
		res, err := hc.Do(req)
		require.NoError(t, err)
		require.NoError(t, res.Body.Close())
		return res.StatusCode, res.Header.Get("Retry-After")
	}
	paths := []string{"/api/terminal?resource=srv", "/api/sessions/" + sid + "/live", "/api/sessions/" + sid + "/moderate",
		"/api/recordings/" + sid + ".cast", "/api/exports/" + uuid.NewString(), "/api/mcp-upstream/callback", "/api/ee/reports/runs/" + uuid.NewString()}
	for _, path := range paths {
		code, _ := status(browser, path)
		require.NotContains(t, []int{http.StatusUnauthorized, http.StatusServiceUnavailable}, code, "control: %s", path)
	}
	keys := map[string]gossh.Signer{"key": s.key, "certificate": cert}
	for name, key := range keys {
		require.True(t, s.allowed(t, key, "alice+srv"), "control: %s", name)
	}
	const began = "SELECT count(*) FROM session"
	before := s.count(t, began)

	back := dbtest.Away(t, s.pool)
	for _, path := range paths {
		for name, hc := range map[string]*http.Client{"browser": browser, "CLI": cli.HTTPClient()} {
			code, retry := status(hc, path)
			assert.Equal(t, http.StatusServiceUnavailable, code, "%s %s", name, path)
			assert.Equal(t, "5", retry, "%s %s", name, path)
		}
	}
	for name, key := range keys {
		out, code := s.execKey(t, key, s.gwSSH, "alice+srv", "echo ok")
		assert.Equal(t, "Gateway is not ready, try again later\r\n", out, name)
		assert.Equal(t, 1, code, name)
	}
	back()
	s.sys.Reset()
	assert.Equal(t, before, s.count(t, began), "nothing began meanwhile")

	require.Eventually(t, func() bool { code, _ := status(browser, paths[3]); return code == http.StatusOK }, wsWait, 100*time.Millisecond, "the recording")
	for name, key := range keys {
		require.Eventually(t, func() bool { return s.allowed(t, key, "alice+srv") }, settle, 100*time.Millisecond, name)
	}
	assert.Zero(t, s.count(t, "SELECT count(*) FROM cli_session WHERE revoked_at IS NOT NULL"))
	cli.AccessExpiry = time.Now()
	require.NoError(t, cli.Save(home))
	_, err = cli.Token(t.Context())
	require.NoError(t, err, "a refresh")
}
