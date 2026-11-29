package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	elasticsearchv1 "github.com/werbot/werbot/gen/werbot/connector/elasticsearch/v1"
)

const denySecretsMessage = "Secret indices are blocked"

// An elasticsearch session through the pool gateway over an SSH
// direct-tcpip channel, against an in-process fake database: the gateway
// logs in with the resource's password. A deny rule refuses DELETE of an
// index; with secret_tables set, a search of all indices touches the
// secret ones (table "*", Ruling C16) and a secrets rule refuses it; a
// search of another index passes. The refused requests never reach the
// database; all three are request lines of the verified querylog.
func TestESThroughPipeline(t *testing.T) {
	s, hc := startStackEnv(t, nil)
	const secret = "werbot-es-e2e-secret-7b20" //nolint:gosec // the test resource password; it must not leak
	var mu sync.Mutex
	var seen []string
	es := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		user, pw, _ := r.BasicAuth()
		mu.Lock()
		seen = append(seen, r.Method+" "+r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Elastic-Product", "Elasticsearch")
		if user != "app" || pw != secret {
			w.WriteHeader(http.StatusUnauthorized)
		}
		_, _ = io.WriteString(w, `{"hits":{"hits":[]}}`)
	}))
	t.Cleanup(es.Close)
	host, port := hostPort(t, es.Listener.Addr().String())
	cfg := &elasticsearchv1.Config{Url: "http://" + net.JoinHostPort(host, strconv.Itoa(int(port))), Username: "app",
		SecretTables: []string{"secret-*"}}
	res := s.createResource(t, s.gatewayID, "es", "elasticsearch", cfg, secret, true)
	s.commandRule(t, res, "deny", denySQLMessage, "destructive")
	s.commandRule(t, res, "deny", denySecretsMessage, "secrets")
	s.resourceReady(t, "es")

	target := "es:" + strconv.Itoa(int(port))
	require.Eventually(t, func() bool { // the rules reach the gateway with a snapshot
		c := s.esClient(t, target)
		defer c.CloseIdleConnections()
		status, reason := esRequest(t, c, "DELETE", "/no_such_index")
		return status == http.StatusForbidden && reason == "werbot: query denied: "+denySQLMessage
	}, settle, 200*time.Millisecond)

	c := s.esClient(t, target)
	status, reason := esRequest(t, c, "DELETE", "/logs")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "werbot: query denied: "+denySQLMessage, reason)
	status, reason = esRequest(t, c, "GET", "/_search")
	assert.Equal(t, http.StatusForbidden, status)
	assert.Equal(t, "werbot: query denied: "+denySecretsMessage, reason)
	status, _ = esRequest(t, c, "GET", "/logs/_search")
	assert.Equal(t, http.StatusOK, status, "the gateway logs in with the resource's password")
	c.CloseIdleConnections()
	mu.Lock()
	assert.Equal(t, []string{"GET /logs/_search"}, seen, "the refused requests never reached the database")
	mu.Unlock()

	sid := lastEndedSession(t, s, res)
	lines := s.querylog(t, hc, sid, secret)
	require.Len(t, lines, 3)
	var decisions []string
	for _, l := range lines {
		assert.Equal(t, "request", l.Kind)
		decisions = append(decisions, l.Decision)
	}
	assert.Equal(t, []string{"deny", "deny", "allow"}, decisions)
	assert.True(t, slices.Contains(lines[1].Classes, "secrets"), "GET /_search touches the secret indices")
	var leaked int
	require.NoError(t, s.pool.QueryRow(context.Background(), "SELECT count(*) FROM audit_event WHERE strpos(data::text, $1) > 0", secret).Scan(&leaked))
	if leaked != 0 {
		t.Fatal("the resource password reached the audit log")
	}
}

// esClient is an HTTP client of alice to target (<resource>:<port>)
// through the gateway: each connection is a direct-tcpip channel of one
// SSH connection of its own.
func (s *stack) esClient(t *testing.T, target string) *http.Client {
	t.Helper()
	resource, _, err := net.SplitHostPort(target)
	require.NoError(t, err)
	c, _, err := s.dial(s.gwSSH, "alice+"+resource, s.key)
	require.NoError(t, err)
	t.Cleanup(func() { _ = c.Close() })
	return &http.Client{Transport: &http.Transport{
		DialContext: func(context.Context, string, string) (net.Conn, error) { return c.Dial("tcp", target) },
	}}
}

// esRequest sends one request to the local port and returns the status and
// the reason of a gateway's refusal ("" for any other reply).
func esRequest(t *testing.T, c *http.Client, method, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, "http://127.0.0.1:9200"+path, nil)
	require.NoError(t, err)
	res, err := c.Do(req)
	require.NoError(t, err)
	defer res.Body.Close() //nolint:errcheck // test client
	var body struct {
		Error struct{ Reason string } `json:"error"`
	}
	if res.Header.Get("X-Werbot-Response") == "1" {
		require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
	}
	return res.StatusCode, body.Error.Reason
}
