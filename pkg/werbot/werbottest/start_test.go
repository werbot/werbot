package werbottest

import (
	"bytes"
	"encoding/json"
	"net"
	"net/http"
	"strings"
	"sync"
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

// TestStartRetriesTakenGatewaySSHPort: with Options.Gateway the embedded
// gateway SSH port is bound before /readyz, so a port another process took
// between freeAddr and the bind stops the server before it is ready and
// Start starts it again on fresh ports.
func TestStartRetriesTakenGatewaySSHPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	envs := 0
	newEnv = func(t testing.TB, dbURL string) map[string]string {
		vars := serverEnv(t, dbURL)
		if envs == 0 {
			vars["WERBOT_GATEWAY_SSH_ADDR"] = ln.Addr().String()
		}
		envs++
		return vars
	}
	t.Cleanup(func() { newEnv = serverEnv })

	s := Start(t, Options{Gateway: true})
	assert.Equal(t, 2, envs, "one start on the taken port, one on fresh ports")
	assert.NotEqual(t, ln.Addr().String(), s.GatewaySSHAddr)
}

// TestStartLogCapture: Options.Log receives the server's JSON log lines.
func TestStartLogCapture(t *testing.T) {
	var log syncWriter
	Start(t, Options{Log: &log})
	lines := strings.Split(strings.TrimSpace(log.String()), "\n")
	var msgs []string
	for _, line := range lines {
		var rec struct{ Msg string }
		require.NoError(t, json.Unmarshal([]byte(line), &rec), "a JSON log line: %q", line)
		msgs = append(msgs, rec.Msg)
	}
	assert.Contains(t, msgs, "server started")
}

// syncWriter is a log writer the test reads while the server writes.
type syncWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *syncWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *syncWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}
