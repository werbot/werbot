package esconnector

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
	"github.com/werbot/werbot/internal/gateway"
)

// curlImage is the stand's Elasticsearch image by digest: its curl is the
// client of the matrix (Ruling G24).
const curlImage = "docker.elastic.co/elasticsearch/elasticsearch:9.5.5@sha256:13b4a40bb095774f5fda635e45fd5677cc6a26565e42b24997b0c72b88e75984"

// curl runs curl of curlImage in a container of its own on the host network
// against the gateway at port with args (the path last); it returns the
// HTTP status curl printed.
func curl(t *testing.T, port string, args ...string) int {
	t.Helper()
	suffix := make([]byte, 4)
	_, _ = rand.Read(suffix)
	run := []string{"run", "--rm", "--name", "werbot-curlcli-" + hex.EncodeToString(suffix), "--network", "host",
		"--entrypoint", "curl", curlImage, "-sS", "-o", "/dev/null", "-w", "%{http_code}"}
	args[len(args)-1] = "http://127.0.0.1:" + port + args[len(args)-1]
	out, err := exec.CommandContext(t.Context(), "docker", append(run, args...)...).Output() //nolint:gosec // a pinned image, the test's own arguments
	require.NoError(t, err)
	code, err := strconv.Atoi(strings.TrimSpace(string(out)))
	require.NoError(t, err)
	return code
}

// TestCurlClients: curl through the gateway to the stand (WERBOT_TEST_ES,
// WERBOT_TEST_NOSQL_CLIENTS=1): the launch hint's request works, a login
// of the client's own is replaced, a browser's request is refused, a write
// goes through.
func TestCurlClients(t *testing.T) {
	if os.Getenv("WERBOT_TEST_NOSQL_CLIENTS") != "1" {
		t.Skip("set WERBOT_TEST_NOSQL_CLIENTS=1 (make e2e-databases) to run the curl matrix")
	}
	base := esStand(t)
	standAccounts(t, base)
	addr := listenGW(t, base, func(c *elasticsearchv1.Config) { c.Username = standApp }, passwordSecret(standPassword),
		gateway.SessionHooks{})
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)

	assert.Equal(t, http.StatusOK, curl(t, port, "/_cat/indices"))
	assert.Equal(t, http.StatusOK, curl(t, port, "-u", "someone:else", "/_cat/indices"))
	assert.Equal(t, http.StatusForbidden, curl(t, port, "-H", "Origin: http://evil.example", "/_cat/indices"))
	assert.Equal(t, http.StatusCreated, curl(t, port, "-X", "POST", "-H", "Content-Type: application/json",
		"-d", `{"msg":"curl"}`, "/werbot-curl/_doc"))
}
