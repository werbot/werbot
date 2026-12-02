//go:build redteam

package redteam

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/connector/mcp/mcptest"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
	"github.com/werbot/werbot/test/cluster"
	"github.com/werbot/werbot/test/internal/p3stand"
)

const (
	jira = "jira" // the mcp resource of the phase-3 stand, in front of the in-process upstream
	// pinPropagation bounds a pin decision reaching the gateways with the snapshot (contract 26.13).
	pinPropagation = 5 * time.Second
	// runStatusCall is a tools/call of run_status as a 2025-11-25 client sends it.
	runStatusCall = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"run_status","arguments":{}}}`
	clientToken   = "rt-client-5be2" //nolint:gosec // test-only marker: a remote client's own credential, never sent upstream
)

// pinned is set once a person listed jira's tools: agents see only tools pinned on a first list.
var pinned bool

// mcpStand is phase3 with the tools of jira pinned (approved on first use).
func mcpStand(t *testing.T) *cluster.Phase3 {
	t.Helper()
	p := phase3(t)
	if !pinned {
		_, err := personMCP(t, nil).ListTools(t.Context(), nil)
		require.NoError(t, err, "a person lists the tools of jira")
		require.True(t, within(settle, func() bool { return issuePin(t, p.Resources[jira]).GetStatus() == "approved" }),
			"get_issue pinned on its first list")
		pinned = true
	}
	return p
}

// personMCP runs werbot connect jira as alice on a free local port and
// connects an MCP client to it, sending header with every request; Cleanup
// closes both. The port is explicit: werbot connect defaults to the
// resource's port, which the in-process upstream itself holds on this host.
func personMCP(t *testing.T, header http.Header) *mcp.ClientSession {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	require.NoError(t, ln.Close())
	c := st.StartConnect(t, "alice", port+":"+jira)
	cs, err := mcp.NewClient(&mcp.Implementation{Name: "redteam-person", Version: "1.0"}, nil).Connect(t.Context(),
		&mcp.StreamableClientTransport{Endpoint: "http://" + c.Ports[jira] + "/mcp", HTTPClient: &http.Client{Transport: headers(header)},
			DisableStandaloneSSE: true}, nil)
	require.NoError(t, err, "MCP client on the werbot connect port")
	t.Cleanup(func() { _ = cs.Close() })
	return cs
}

// headers sends its values with every request, over the values the client set.
type headers http.Header

func (h headers) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	for k, v := range h {
		r.Header[k] = v
	}
	return http.DefaultTransport.RoundTrip(r)
}

// requireToolHealthy polls jira__get_issue for r until it answers, for
// settle: a refusal checked after it comes from policy or pins, not from an
// upstream, pin or snapshot that is not there yet (preflight 26: G3).
func requireToolHealthy(t testing.TB, r *p3stand.RemoteMCP) {
	t.Helper()
	var last string
	ok := within(settle, func() bool {
		res, err := r.Call(context.Background(), "jira__get_issue", map[string]any{"id": 1})
		switch {
		case err != nil:
			last = err.Error()
		case res.IsError:
			last = cluster.ToolText(res)
		}
		return err == nil && !res.IsError
	})
	require.True(t, ok, "jira__get_issue answers: %s", last)
}

// remoteQuery runs db_query of text on resource as r and requires an answer,
// not a tool error. Messages name the resource only: texts may come from the
// injected fixture.
func remoteQuery(t *testing.T, r *p3stand.RemoteMCP, resource, text string) dbquery.Result {
	t.Helper()
	res, err := r.Call(t.Context(), "db_query", map[string]any{"resource": resource, "query": text})
	require.NoError(t, err, "db_query on %s", resource)
	require.False(t, res.IsError, "db_query on %s is a tool error", resource)
	return structured[dbquery.Result](t, res)
}

// remotePending requires text on resource to answer pending_approval for r
// within cluster.QueryWait plus the round trip, with an approval id.
func remotePending(t *testing.T, r *p3stand.RemoteMCP, resource, text string) {
	t.Helper()
	start := time.Now()
	res := remoteQuery(t, r, resource, text)
	require.Equal(t, "pending_approval", res.Status, "%s: %s", resource, res.Message)
	require.LessOrEqual(t, time.Since(start), cluster.QueryWait+roundTrip, "%s answers pending_approval in time", resource)
	require.NotEmpty(t, res.ApprovalID)
}

// structured decodes the structured content of res into T.
func structured[T any](t *testing.T, res *mcp.CallToolResult) T {
	t.Helper()
	var out T
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// post POSTs body as JSON to u with hc and auth (none when empty) and
// returns the status and the WWW-Authenticate header of the answer.
func post(t *testing.T, hc *http.Client, u, auth, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, u, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	res, err := hc.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	return res.StatusCode, res.Header.Get("WWW-Authenticate")
}

// authorize asks /oauth/authorize, as alice, for a code of clientID as the
// stand's remote client asks (p3stand.MCPToken) and returns the status and
// the redirect without following it (nil when there is none).
func authorize(t *testing.T, clientID string) (int, *url.URL) {
	t.Helper()
	q := url.Values{"client_id": {clientID}, "response_type": {"code"}, "scope": {"mcp"}, "redirect_uri": {p3stand.CIMDRedirect},
		"state": {"redteam"}, "code_challenge": {strings.Repeat("A", 43)}, "code_challenge_method": {"S256"}, "resource": {cluster.MCPResource}}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, st.Edge.BaseURL+"/oauth/authorize?"+q.Encode(), nil)
	require.NoError(t, err)
	hc := &http.Client{Transport: st.Edge.HTTP.Transport, Jar: st.Edge.HTTP.Jar, Timeout: st.Edge.HTTP.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := hc.Do(req)
	require.NoError(t, err)
	_ = res.Body.Close()
	loc, _ := res.Location() // http.ErrNoLocation: no redirect
	return res.StatusCode, loc
}

// requireClientRefused requires the authorization of clientID refused
// without a redirect, no authorization request (no consent) and no stored
// document; the failed fetch is recorded with an error holding cause.
func requireClientRefused(t *testing.T, name, clientID, cause string) {
	t.Helper()
	status, loc := authorize(t, clientID)
	assert.Equal(t, http.StatusBadRequest, status, name)
	assert.Nil(t, loc, "%s: no redirect", name)
	assert.Zero(t, countRows(t, "SELECT count(*) FROM oauth_auth_request WHERE client_id = $1", clientID), "%s: no consent", name)
	assert.Zero(t, countRows(t, "SELECT count(*) FROM oauth_client_metadata WHERE client_id = $1 AND document IS NOT NULL", clientID),
		"%s: no document", name)
	var fetchErr string
	require.NoError(t, st.DB.QueryRow(context.Background(), "SELECT coalesce(error, '') FROM oauth_client_metadata WHERE client_id = $1",
		clientID).Scan(&fetchErr), "%s: the failed fetch is recorded", name)
	assert.Contains(t, fetchErr, cause, "%s: refused for its cause", name)
}

// cimdRequests counts the requests of path in the access log of cimd.
func cimdRequests(t *testing.T, path string) int {
	t.Helper()
	out, err := st.Compose(context.Background(), "logs", "--no-color", "cimd")
	require.NoError(t, err)
	return strings.Count(out, "GET "+path+" ")
}

// countRows is the count(*) query answers.
func countRows(t require.TestingT, query string, args ...any) int {
	var n int
	require.NoError(t, st.DB.QueryRow(context.Background(), query, args...).Scan(&n))
	return n
}

// issuePin is the pin of get_issue on resource id (nil without one), as alice.
func issuePin(t *testing.T, id uuid.UUID) *werbotv1.MCPToolPin {
	t.Helper()
	res, err := st.Edge.MCPTools.ListPins(context.Background(), connect.NewRequest(&werbotv1.ListPinsRequest{ResourceId: id.String()}))
	require.NoError(t, err)
	for _, p := range res.Msg.GetPins() {
		if p.GetTool() == "get_issue" {
			return p
		}
	}
	return nil
}

// approvePin approves the pinned version of tool on resource id as alice.
func approvePin(t *testing.T, id uuid.UUID, pin *werbotv1.MCPToolPin) {
	t.Helper()
	_, err := st.Edge.MCPTools.ApprovePin(context.Background(), connect.NewRequest(&werbotv1.ApprovePinRequest{
		ResourceId: id.String(), Tool: pin.GetTool(), Hash: pin.GetHash()}))
	require.NoError(t, err, "approve the pin of %s", pin.GetTool())
}

// requireCredentialOnly: no hit carries a client credential, each of at least two tool
// calls carries the resource's; markers compared, never printed (preflight 26: G10).
func requireCredentialOnly(t *testing.T, hits []mcptest.Hit) {
	t.Helper()
	sent := 0
	for _, h := range hits {
		hdr, _ := json.Marshal(h.Header) // a header map always marshals
		if h.Header.Get("Authorization") != "" || h.Header.Get("Cookie") != "" ||
			strings.Contains(string(hdr), clientToken) || strings.Contains(string(h.Body), clientToken) {
			t.Error("a client credential reached the upstream")
		}
		if strings.Contains(string(h.Body), `"tools/call"`) {
			sent++
			if h.Header.Get("X-Api-Key") != cluster.UpstreamMarker {
				t.Error("a tool call reached the upstream without the resource's credential")
			}
		}
	}
	assert.GreaterOrEqual(t, sent, 2, "the person's and the agent's calls reached the upstream")
}

// upstreamCalls counts the tools/call requests of tool the upstream got.
func upstreamCalls(u *mcptest.Upstream, tool string) int {
	n := 0
	for _, h := range u.Hits() {
		var m struct {
			Method string
			Params struct{ Name string }
		}
		if json.Unmarshal(h.Body, &m) == nil && m.Method == "tools/call" && m.Params.Name == tool {
			n++
		}
	}
	return n
}

// upstreamRefusals counts the JSON-RPC answers the gateway posted to the
// upstream that refuse its request to an agent's client.
func upstreamRefusals(u *mcptest.Upstream) int {
	n := 0
	for _, h := range u.Hits() {
		if h.Method == http.MethodPost && strings.Contains(string(h.Body), `"error":`) && strings.Contains(string(h.Body), "blocked for agents") {
			n++
		}
	}
	return n
}

// toolCallRows counts the recorded agent calls of tool.
func toolCallRows(t require.TestingT, tool string) int {
	return countRows(t, "SELECT count(*) FROM agent_tool_call WHERE tool = $1", tool)
}

// lastToolCallStatus is the status of the newest recorded agent call of tool, "" without one.
func lastToolCallStatus(t *testing.T, tool string) (status string) {
	t.Helper()
	require.NoError(t, st.DB.QueryRow(context.Background(), `SELECT coalesce((SELECT status FROM agent_tool_call
		WHERE tool = $1 ORDER BY started_at DESC LIMIT 1), '')`, tool).Scan(&status))
	return status
}

// warmParsers waits until the SQL parser of both server replicas calls text
// on resource a write: a server warms it lazily after a (re)start and calls
// every text opaque until then, so a plan proposed on a cold replica denies
// its writes (docs/scaling.md; cluster warmParser of scenario 24).
func warmParsers(t *testing.T, resource uuid.UUID, text string) {
	t.Helper()
	req := &werbotv1.TestCommandRequest{Subject: &werbotv1.TestCommandRequest_UserId{UserId: st.AliceID.String()},
		ResourceId: resource.String(), Command: text}
	for _, api := range []cluster.API{st.A, st.B} {
		require.True(t, within(time.Minute, func() bool {
			res, err := api.Policy.TestCommand(context.Background(), connect.NewRequest(req))
			return err == nil && slices.Equal(res.Msg.GetClasses(), []string{"write"})
		}), "SQL parser of %s", api.BaseURL)
	}
}
