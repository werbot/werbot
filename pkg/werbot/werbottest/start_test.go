package werbottest

import (
	"net"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStartRetriesTakenPort: a server whose relay port another process took
// between freeAddr and its bind stops before it is ready; Start starts it
// again on fresh ports and returns a ready server.
func TestStartRetriesTakenPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	envs := 0
	newEnv = func(t testing.TB, dbURL string) map[string]string {
		vars := serverEnv(t, dbURL)
		if envs == 0 {
			vars["WERBOT_INTERNAL_ADDR"], vars["WERBOT_INTERNAL_URL"] = ln.Addr().String(), "https://"+ln.Addr().String()
		}
		envs++
		return vars
	}
	t.Cleanup(func() { newEnv = serverEnv })

	s := Start(t, Options{})
	assert.Equal(t, 2, envs, "one start on the taken port, one on fresh ports")
	res, err := http.Get(s.URL + "/readyz")
	require.NoError(t, err)
	_ = res.Body.Close()
	assert.Equal(t, http.StatusOK, res.StatusCode)
}
