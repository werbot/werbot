package redisconnector

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// cliImage is the stand's Redis image by digest: its redis-cli is the
// client of the matrix (Ruling G24).
const cliImage = "redis:8.10.3-alpine@sha256:7958cfbb9d152f87dadfbc89f1b0b15938f0b81ff8982feb327476f4911935c3"

// runCLI runs redis-cli in a container of its own on the host network
// against the gateway at port with args; it returns the exit code and the
// client's output with its errors.
func runCLI(t *testing.T, port string, args ...string) (int, string) {
	t.Helper()
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	run := []string{"run", "--rm", "--name", "werbot-rediscli-" + hex.EncodeToString(suffix), "--network", "host",
		cliImage, "redis-cli", "-h", "127.0.0.1", "-p", port}
	cmd := exec.CommandContext(t.Context(), "docker", append(run, args...)...) //nolint:gosec // a pinned image, the test's own arguments
	out, err := cmd.CombinedOutput()
	if ee, ok := errors.AsType[*exec.ExitError](err); ok {
		return ee.ExitCode(), string(out)
	}
	require.NoError(t, err, "docker runs")
	return 0, string(out)
}

// TestRedisCLIClients runs redis-cli over RESP2 and RESP3 through the
// gateway against the stand's Redis: commands pass, a denied one reads the
// gateway's text, and the client's own AUTH never reaches the database.
func TestRedisCLIClients(t *testing.T) {
	if os.Getenv("WERBOT_TEST_NOSQL_CLIENTS") != "1" {
		t.Skip("WERBOT_TEST_NOSQL_CLIENTS is not 1 (make e2e-databases)")
	}
	addr := standAddr(t, "WERBOT_TEST_REDIS")
	g := startGW(t, addr, gwOpts{secret: standPassword, hooks: denyDestructive("no flush")})
	_, port, err := net.SplitHostPort(g.addr)
	require.NoError(t, err)
	for _, proto := range []string{"-2", "-3"} {
		code, out := runCLI(t, port, proto, "SET", "werbot:cli", "v")
		require.Equal(t, 0, code, out)
		require.Equal(t, "OK", strings.TrimSpace(out))
		code, out = runCLI(t, port, proto, "--user", "someone", "--pass", "not-a-db-password", "--no-auth-warning", "GET", "werbot:cli")
		require.Equal(t, 0, code, out)
		require.Equal(t, "v", strings.TrimSpace(out), "the client's AUTH is answered by the gateway")
		_, out = runCLI(t, port, proto, "FLUSHALL")
		require.Contains(t, out, "werbot: query denied: no flush")
	}
}
