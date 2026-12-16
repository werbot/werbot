package app

import (
	"context"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	jose "github.com/go-jose/go-jose/v4"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	mcpv1 "github.com/werbot/werbot/gen/werbot/connector/mcp/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
)

// addJira creates the mcp resource "jira" of cfg in pool gw, bound to
// alice, and returns it with the port of its url.
func (s *stack) addJira(t *testing.T, gw uuid.UUID, cfg *mcpv1.Config) (uuid.UUID, uint32) {
	t.Helper()
	id := s.createResource(t, gw, "jira", "mcp", cfg, "", true)
	u, err := url.Parse(cfg.GetUrl())
	require.NoError(t, err)
	_, port := hostPort(t, u.Host)
	return id, port
}

// certPEM is the PEM of the certificate of a test TLS server: every
// httptest TLS server presents the same one.
func certPEM(srv *httptest.Server) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}))
}

// mcpConnect connects the go-sdk client "claude-code" to endpoint through
// hc, without the standalone SSE stream: every request is a POST.
func mcpConnect(t *testing.T, endpoint string, hc *http.Client) *mcp.ClientSession {
	t.Helper()
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil).Connect(context.Background(),
		&mcp.StreamableClientTransport{Endpoint: endpoint, HTTPClient: hc, DisableStandaloneSSE: true, MaxRetries: -1}, nil)
	require.NoError(t, err)
	return cs
}

// mcpVia is alice's MCP client of jira (at port) through the gateway at
// s.gwSSH: each HTTP connection is a direct-tcpip channel of one SSH
// connection, so one gateway session per connection. closeAll ends the
// client and its connections; the test cleanup calls it too.
func (s *stack) mcpVia(t *testing.T, port uint32) (cs *mcp.ClientSession, closeAll func()) {
	t.Helper()
	c, _, err := s.dial(s.gwSSH, "alice+jira", s.key)
	require.NoError(t, err)
	target := net.JoinHostPort("jira", strconv.Itoa(int(port)))
	tr := &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) { return c.Dial("tcp", target) }}
	cs = mcpConnect(t, "http://127.0.0.1/mcp", &http.Client{Transport: tr})
	var once sync.Once
	closeAll = func() {
		once.Do(func() {
			_ = cs.Close()
			tr.CloseIdleConnections()
			_ = c.Close()
		})
	}
	t.Cleanup(closeAll)
	return cs, closeAll
}

// endedSessions waits up to 20s until every session of resource has ended
// and returns them. werbot connect opens one channel, so one gateway
// session, per TCP connection, and an HTTP client may dial a second one
// while the SSE body of the last answer is still being read.
func endedSessions(t *testing.T, s *stack, resource uuid.UUID) []uuid.UUID {
	t.Helper()
	var ids []uuid.UUID
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		rows, err := s.pool.Query(context.Background(), `SELECT id, ended_at IS NOT NULL FROM session WHERE resource_id = $1`, resource)
		require.NoError(c, err)
		defer rows.Close()
		ids = ids[:0]
		for rows.Next() {
			var id uuid.UUID
			var ended bool
			require.NoError(c, rows.Scan(&id, &ended))
			assert.True(c, ended, "session %s has not ended", id)
			ids = append(ids, id)
		}
		require.NoError(c, rows.Err())
		assert.NotEmpty(c, ids)
	}, 20*time.Second, 100*time.Millisecond)
	return ids
}

// toolNames lists the tools of cs by name.
func toolNames(t *testing.T, cs *mcp.ClientSession) []string {
	t.Helper()
	res, err := cs.ListTools(context.Background(), nil)
	require.NoError(t, err)
	var out []string
	for _, tl := range res.Tools {
		out = append(out, tl.Name)
	}
	return out
}

// callTool calls tool name of cs with args.
func callTool(t *testing.T, cs *mcp.ClientSession, name string, args any) *mcp.CallToolResult {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	return res
}

// listsTools waits until a new session of alice on jira lists want and not
// absent ("": none): the rules have reached the gateway snapshot. A
// person's list pins the tools it learns. jira must be ready.
func (s *stack) listsTools(t *testing.T, port uint32, want, absent string) {
	t.Helper()
	for deadline := time.Now().Add(settle); ; time.Sleep(200 * time.Millisecond) {
		cs, closeAll := s.mcpVia(t, port)
		names := toolNames(t, cs)
		closeAll()
		if slices.Contains(names, want) && (absent == "" || !slices.Contains(names, absent)) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("tools/list of jira is %v, want %s without %q", names, want, absent)
		}
	}
}

// callUntilOK calls tool of m until a call is not a tool error, at most for d.
func callUntilOK(t *testing.T, m *mcpClient, tool string, args any, d time.Duration) *mcp.CallToolResult {
	t.Helper()
	for deadline := time.Now().Add(d); ; time.Sleep(100 * time.Millisecond) {
		res := m.call(t, tool, args)
		if !res.IsError {
			return res
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s still fails after %v: %s", tool, d, toolText(res))
		}
	}
}

// customPolicy creates the enabled custom policy name with cedar as alice.
func (s *stack) customPolicy(t *testing.T, name, cedar string) {
	t.Helper()
	_, err := s.api.pol.CreateCustomPolicy(context.Background(), connect.NewRequest(&werbotv1.CreateCustomPolicyRequest{
		Name: name, Cedar: cedar, Enabled: true}))
	require.NoError(t, err)
}

// toolForbid is the Cedar text of a forbid of the tools matching glob on
// resource for principal (as the web UI writes tool rules).
func toolForbid(principal string, resource uuid.UUID, glob string) string {
	return fmt.Sprintf(`forbid (%s, action == Werbot::Action::"mcp.call", resource == Werbot::Resource::"%s") when { context.tool like "%s" };`,
		principal, resource, glob)
}

// auditCount counts the audit events of action whose data has key = value.
func (s *stack) auditCount(t require.TestingT, action, key, value string) int {
	var n int
	require.NoError(t, s.pool.QueryRow(context.Background(),
		"SELECT count(*) FROM audit_event WHERE action = $1 AND data->>$2 = $3", action, key, value).Scan(&n))
	return n
}

// assertionCheck is an upstream's check of X-Werbot-Assertion against the
// JWKS of the server at keys: signature (ES256, the key of its kid), iss,
// aud and the time claims. It keeps the claims of every request.
type assertionCheck struct {
	keys, issuer, audience string
	mu                     sync.Mutex
	claims                 []map[string]any
	failed                 []string
}

// wrap refuses a request whose assertion fails the check with 403 (a 401
// would make the gateway sign a new one) before next serves it.
func (a *assertionCheck) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw := r.Header.Get("X-Werbot-Assertion")
		if raw == "" { // the gateway's health probe sends no credential
			http.Error(w, "assertion required", http.StatusForbidden)
			return
		}
		c, err := a.verify(raw)
		a.mu.Lock()
		if err != nil {
			a.failed = append(a.failed, err.Error())
		} else {
			a.claims = append(a.claims, c)
		}
		a.mu.Unlock()
		if err != nil {
			http.Error(w, "invalid assertion", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (a *assertionCheck) verify(raw string) (map[string]any, error) {
	res, err := http.Get(a.keys) //nolint:noctx // loopback test server
	if err != nil {
		return nil, err
	}
	defer res.Body.Close() //nolint:errcheck // test client
	var set jose.JSONWebKeySet
	if err := json.NewDecoder(res.Body).Decode(&set); err != nil {
		return nil, err
	}
	jws, err := jose.ParseSigned(raw, []jose.SignatureAlgorithm{jose.ES256})
	if err != nil {
		return nil, err
	}
	keys := set.Key(jws.Signatures[0].Header.KeyID)
	if len(keys) != 1 {
		return nil, errors.New("no key of the kid in the JWKS")
	}
	payload, err := jws.Verify(keys[0])
	if err != nil {
		return nil, err
	}
	var c map[string]any
	if err := json.Unmarshal(payload, &c); err != nil {
		return nil, err
	}
	return c, a.checkClaims(c)
}

// checkClaims checks iss, aud and that the assertion is valid now.
func (a *assertionCheck) checkClaims(c map[string]any) error {
	now := float64(time.Now().Unix())
	exp, _ := c["exp"].(float64)
	nbf, _ := c["nbf"].(float64)
	if c["iss"] != a.issuer || c["aud"] != a.audience || exp <= now || nbf > now {
		return fmt.Errorf("claims iss %v aud %v nbf %v exp %v", c["iss"], c["aud"], nbf, exp)
	}
	return nil
}

// last is the claims of the last request that passed and the errors of
// those that failed.
func (a *assertionCheck) last() (map[string]any, string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var c map[string]any
	if len(a.claims) > 0 {
		c = a.claims[len(a.claims)-1]
	}
	return c, strings.Join(a.failed, "; ")
}
