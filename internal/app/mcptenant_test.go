package app

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/mcpremote"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/clientip"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// tokensOf is a mcpremote.TokenVerifier of the tokens by their text.
type tokensOf map[string]mcpremote.Token

func (v tokensOf) VerifyAccessToken(_ context.Context, raw string) (mcpremote.Token, error) {
	t, ok := v[raw]
	if !ok {
		return mcpremote.Token{}, apperr.ErrUnauthenticated
	}
	return t, nil
}

// The names of the resources of mcpTenants, also the tokens of the agents that may use them.
const nameInA, nameInB = "name-in-a", "name-in-b"

// mcpTenants serves one /mcp to the agents of the same person in A and in B, each with a
// resource that they may use and request, and returns B and a client by token.
func mcpTenants(t *testing.T, s stage4) (b uuid.UUID, client func(token string) *mcp.ClientSession) {
	t.Helper()
	exec := func(query string, args ...any) {
		_, err := s.sys.Exec(t.Context(), query, args...)
		require.NoError(t, err)
	}
	a, b := dbtest.Org(t, s.pool), dbtest.Org(t, s.pool)
	person := dbtest.User(t, s.pool, b, "member")
	exec("INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", a, person)
	tokens := tokensOf{}
	for name, org := range map[string]uuid.UUID{nameInA: a, nameInB: b} {
		dbtest.User(t, s.pool, org, "owner") // can approve
		resource := dbtest.Resource(t, s.pool, org, name, nil)
		exec("INSERT INTO access_binding (org_id, subject_type, subject_id, resource_id, created_by) VALUES ($1, 'user', $2, $3, $2)", org, person, resource)
		exec(`INSERT INTO approval_policy (org_id, name, mode, resource_selector, requesters, approvers)
			VALUES ($1, 'agents', 'manual', jsonb_build_object('resource_ids', jsonb_build_array($2::text)), '{"all_agents": true}', '{}')`, org, resource.String())
		agent := dbtest.Agent(t, s.pool, org, person, "claude-code")
		tokens[name] = mcpremote.Token{OrgID: org, UserID: person, CLISessionID: dbtest.Fixture{OrgID: org}.MCPSession(t, s.pool, person, agent), AgentID: agent,
			Audience: mcpremote.Resource(testPublicURL), ClientKind: "cimd", Scopes: []string{"mcp"}, Expiry: time.Now().Add(time.Hour)}
	}
	logger := slog.New(slog.DiscardHandler)
	cfg := mcpremote.Config{PublicURL: testPublicURL, WebURL: testPublicURL,
		Allow: func(context.Context, string, int, time.Duration) (bool, error) { return true, nil }}
	endpoint := mcpremote.Handler(cfg, tokens, mcpRuns{s.d.Agents, s.d.Identity}, s.d.Relay, remoteAPI(s.d, logger), logger)
	srv := httptest.NewServer(clientip.Middleware(nil)(withMCP(endpoint, http.NotFoundHandler())))
	t.Cleanup(func() { srv.Close(); _ = endpoint.Close() })
	return b, func(token string) *mcp.ClientSession {
		t.Helper()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil).Connect(t.Context(),
			&mcp.StreamableClientTransport{Endpoint: srv.URL + mcpPath, DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: bearerTransport(token)}}, nil)
		require.NoError(t, err)
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}
}

// TestMCPForeignOrganization: the agent of A gets from every tool that takes a resource the
// same answer for the name of one of B as for a name that nobody has, sees nothing of B in
// the lists, and no row of B changes. The agent of B gets further with the same calls.
func TestMCPForeignOrganization(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	b, client := mcpTenants(t, s)
	inA, inB := client(nameInA), client(nameInB)
	calls := map[string]string{ // by tool: its arguments, NAME for that of the resource
		"ssh_exec":       `{"resource": "NAME", "command": "id"}`,
		"db_query":       `{"resource": "NAME", "query": "SELECT 1"}`,
		"http_request":   `{"resource": "NAME", "method": "GET", "path": "/"}`,
		"request_access": `{"resource": "NAME", "reason": "x"}`,
		"propose_plan":   `{"reason": "x", "steps": [{"resource": "NAME", "command": "id"}]}`,
	}
	tools, err := inA.ListTools(t.Context(), nil)
	require.NoError(t, err)
	for _, tool := range tools.Tools {
		schema, err := json.Marshal(tool.InputSchema)
		require.NoError(t, err)
		assert.Equal(t, strings.Contains(string(schema), `"resource":`), calls[tool.Name] != "", "a case for each tool that takes a resource: %s", tool.Name)
	}
	ask := func(cs *mcp.ClientSession, name, resource string) string {
		t.Helper()
		return toolText(callTool(t, cs, name, json.RawMessage(strings.ReplaceAll(calls[name], "NAME", resource))))
	}
	read := func(cs *mcp.ClientSession, name string) string {
		t.Helper()
		res := callTool(t, cs, name, map[string]any{})
		require.False(t, res.IsError, toolText(res))
		return toolText(res)
	}

	// B first: what the endpoint keeps of its run must not reach A
	require.Contains(t, read(inB, "list_resources"), nameInB, "control")
	var request struct {
		ID uuid.UUID `json:"request_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(ask(inB, "request_access", nameInB)), &request))
	require.Contains(t, read(inB, "run_status"), request.ID.String(), "control")

	rows := &supportServer{lifeServer: &lifeServer{sys: s.sys}}
	before := rows.digest(t, b)
	list := read(inA, "list_resources")
	assert.Contains(t, list, nameInA)
	assert.NotContains(t, list, nameInB)
	assert.NotContains(t, read(inA, "run_status"), request.ID.String())
	refused := map[string]string{}
	for name := range calls {
		unknown := ask(inA, name, "name-of-none")
		require.Regexp(t, `not found|unknown resource`, unknown, name)
		refused[name] = strings.ReplaceAll(unknown, "name-of-none", nameInB)
		assert.Equal(t, refused[name], ask(inA, name, nameInB), name)
	}
	assert.Equal(t, before, rows.digest(t, b), "the rows of B")
	for name := range calls {
		assert.NotEqual(t, refused[name], ask(inB, name, nameInB), "control: %s", name)
	}
}
