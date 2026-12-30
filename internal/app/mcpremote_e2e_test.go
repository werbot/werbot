package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/fieldmaskpb"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// remoteStack is a stack whose gateway snapshot holds srv and the MCP
// replica B; the gateway's tunnel is on the stack's replica A.
func remoteStack(t *testing.T) (*stack, uuid.UUID, *remoteReplica) {
	t.Helper()
	s, srv := cliStack(t)
	s.keyReady(t)
	return s, srv, s.startRemoteReplica(t)
}

// mcpSessionOf is the MCP client session of alice's agent "claude-code".
func (s *stack) mcpSessionOf(t *testing.T) (session, agent uuid.UUID, clientID string) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(context.Background(), `SELECT c.id, c.agent_id, c.client_id FROM cli_session c
		JOIN agent a ON a.id = c.agent_id WHERE a.name = 'claude-code' AND a.sponsor_user_id = $1`, s.alice).Scan(&session, &agent, &clientID))
	return session, agent, clientID
}

// gatewaySessions counts the gateway sessions of the runs of agent.
func (s *stack) gatewaySessions(t *testing.T, agent uuid.UUID) int {
	t.Helper()
	return s.count(t, "SELECT count(*) FROM session WHERE agent_run_id IN (SELECT id FROM agent_run WHERE agent_id = $1)", agent)
}

// TestE2ERemoteMCPFlow: an MCP client authorizes on replica B by OAuth
// (PRM, AS metadata, CIMD, S256, resource, consent with alice's cookie, iss)
// and runs list_resources, ssh_exec and db_query; the gateway's tunnel is on
// replica A. One agent "claude-code" sponsored by alice, its client session,
// one run of the session, three tool calls of source server, and gateway
// sessions on the internal web entry with the run (and the exec's tool call).
// The client's token is in no ticket and no session.
func TestE2ERemoteMCPFlow(t *testing.T) {
	tg := newPGTarget(t) // before the stack: it drops after replica B and the gateway stopped
	s, _, r := remoteStack(t)
	db := s.addDB(t, tg)
	_, _, err := s.startGateway(t, s.token)
	require.NoError(t, err)
	s.readonlyStatus(t, db, "ok")
	s.denyDestructiveSQL(t, db, tg) // the verified credential has reached the gateway snapshot
	c := r.connect(t)

	list := c.call(t, "list_resources", map[string]any{})
	require.False(t, list.IsError, toolText(list))
	raw, err := json.Marshal(list.StructuredContent)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"srv"`)
	out := c.exec(t, "uname")
	assertExec(t, "ok", out, "uname")
	assert.Equal(t, "Linux\n", out.Stdout)
	q := c.query(t, "SELECT 1")
	assert.Equal(t, dbquery.StatusOK, q.Status)
	assert.Equal(t, [][]any{{"1"}}, q.Rows)

	ctx := context.Background()
	session, agent, clientID := s.mcpSessionOf(t)
	assert.Equal(t, r.clientID, clientID)
	var run uuid.UUID
	require.NoError(t, s.sys.QueryRow(ctx, "SELECT id FROM agent_run WHERE cli_session_id = $1", session).Scan(&run))
	assert.Equal(t, 1, s.count(t, "SELECT count(*) FROM agent_run WHERE agent_id = $1", agent), "one run of the session")
	assert.Equal(t, 3, s.count(t, "SELECT count(*) FROM agent_tool_call WHERE run_id = $1 AND source = 'server'", run))
	assert.Equal(t, 0, s.count(t, "SELECT count(*) FROM agent_tool_call WHERE run_id = $1 AND source <> 'server'", run))
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		assert.Equal(c, 1, s.count(t, `SELECT count(*) FROM session WHERE agent_run_id = $1 AND kind = 'exec'
			AND front = 'web' AND transport = 'internal' AND tool_call_id IS NOT NULL AND command = 'uname'`, run))
		assert.Equal(c, 1, s.count(t, `SELECT count(*) FROM session WHERE agent_run_id = $1 AND kind = 'stream'
			AND front = 'web' AND transport = 'internal'`, run))
	}, 10*time.Second, 100*time.Millisecond)

	access, refresh := c.accessToken(t)
	for _, q := range []string{"SELECT count(*) FROM stream_ticket t WHERE strpos(t::text, $1) > 0",
		"SELECT count(*) FROM session t WHERE strpos(t::text, $1) > 0"} {
		for _, tok := range []string{access, refresh} {
			if s.count(t, q, tok) != 0 {
				t.Fatal("a client token reached a ticket or a gateway session")
			}
		}
	}
}

// TestE2EMCPTokenOnAPI: audiences never mix. An MCP access token is
// Unauthenticated on the API of either replica; a CLI (API) token and an
// agent run token are 401 invalid_token on /mcp.
func TestE2EMCPTokenOnAPI(t *testing.T) {
	s, _, r := remoteStack(t)
	c := r.connect(t)
	require.False(t, c.call(t, "run_status", map[string]any{}).IsError)
	access, _ := c.accessToken(t)
	for _, api := range []string{r.url, s.url} {
		res := werbotv1connect.NewResourceServiceClient(&http.Client{Transport: bearerTransport(access)}, api)
		_, err := res.ListAccessibleResources(context.Background(), connect.NewRequest(&werbotv1.ListAccessibleResourcesRequest{}))
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err), api)
	}

	_, p := s.cliLogin(t, false)
	run, err := p.ExchangeAgent(context.Background(), "e2e", "test", "")
	require.NoError(t, err)
	for name, hc := range map[string]*http.Client{"cli": p.HTTPClient(), "agent run": run.HTTPClient()} {
		code, hdr := mcpPost(t, hc, s.url)
		assert.Equal(t, http.StatusUnauthorized, code, name)
		assert.Contains(t, hdr, `error="invalid_token"`, name)
	}
}

// TestE2ERemoteMCPRunGates: a paused run is not replaced and a frozen agent
// runs nothing: the next tools/call is a tool error and no gateway session
// starts; once resumed and unfrozen, and the gateway has a snapshot of that,
// the same run goes on.
func TestE2ERemoteMCPRunGates(t *testing.T) {
	s, _, r := remoteStack(t)
	c := r.connect(t)
	assertExec(t, "ok", c.exec(t, "uname"), "uname")
	_, agent, _ := s.mcpSessionOf(t)
	ctx := context.Background()
	exec := func(sql string) {
		_, err := s.sys.Exec(ctx, sql, agent)
		require.NoError(t, err)
	}
	before := s.gatewaySessions(t, agent)

	exec("UPDATE agent_run SET status = 'paused' WHERE agent_id = $1")
	assert.Contains(t, c.execError(t), "agent run is paused")
	assert.Equal(t, 1, s.count(t, "SELECT count(*) FROM agent_run WHERE agent_id = $1", agent), "a paused run is not replaced")
	exec("UPDATE agent_run SET status = 'running' WHERE agent_id = $1")

	exec("UPDATE agent SET status = 'frozen' WHERE id = $1")
	assert.NotEmpty(t, c.execError(t))
	assert.Equal(t, before, s.gatewaySessions(t, agent), "no gateway call while paused or frozen")
	exec("UPDATE agent SET status = 'active' WHERE id = $1")
	// The server refuses at once, the gateway allows again with its next
	// snapshot: until then it may hold the paused or frozen state. A snapshot
	// reads the agents after the bindings, so one with a later binding has them.
	s.addResource(t, "later", "ssh")
	s.resourceReady(t, "later")
	assertExec(t, "ok", c.exec(t, "uname"), "uname")
	assert.Equal(t, 1, s.count(t, "SELECT count(*) FROM agent_run WHERE agent_id = $1", agent))
}

// TestE2ERemoteMCPRevokedSession: alice revokes the MCP client session from
// her CLI sessions; the next tools/call is a tool error without a gateway
// call, and the refresh token is invalid_grant.
func TestE2ERemoteMCPRevokedSession(t *testing.T) {
	s, _, r := remoteStack(t)
	c := r.connect(t)
	assertExec(t, "ok", c.exec(t, "uname"), "uname")
	session, agent, _ := s.mcpSessionOf(t)
	before := s.gatewaySessions(t, agent)

	_, err := browserOn(t, s.url).sessions.RevokeCLISession(context.Background(),
		connect.NewRequest(&werbotv1.RevokeCLISessionRequest{Id: session.String()}))
	require.NoError(t, err)
	assert.NotEmpty(t, c.execError(t))
	assert.Equal(t, before, s.gatewaySessions(t, agent), "no gateway call for a revoked session")

	_, refresh := c.accessToken(t)
	res, err := http.PostForm(r.url+"/oauth/token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh},
		"client_id": {r.clientID}, "resource": {r.url + mcpPath}})
	require.NoError(t, err)
	var body struct {
		Error string `json:"error"`
	}
	require.NoError(t, json.NewDecoder(res.Body).Decode(&body))
	_ = res.Body.Close()
	assert.Equal(t, http.StatusBadRequest, res.StatusCode)
	assert.Equal(t, "invalid_grant", body.Error)
}

// TestE2ERemoteMCPDomainNotAllowed: serve reads the organization's MCP
// client domains; a client outside them gets no consent and no agent.
func TestE2ERemoteMCPDomainNotAllowed(t *testing.T) {
	s := startStack(t)
	r := s.startRemoteReplica(t)
	ctx := context.Background()
	_, err := werbotv1connect.NewSettingsServiceClient(s.aliceHTTP(t), s.url).UpdateSettings(ctx, connect.NewRequest(&werbotv1.UpdateSettingsRequest{
		Settings:   &werbotv1.OrgSettings{McpAllowedClientDomains: []string{"corp.example"}},
		UpdateMask: &fieldmaskpb.FieldMask{Paths: []string{"mcp_allowed_client_domains"}}}))
	require.NoError(t, err)

	b := browserOn(t, r.url)
	noFollow := &http.Client{Jar: b.hc.Jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noFollow.Get(authorizeURL(r.url, r.url, r.clientID))
	require.NoError(t, err)
	_ = res.Body.Close()
	loc, err := res.Location()
	require.NoError(t, err, "authorize answers %d", res.StatusCode)
	id := loc.Query().Get("id")
	_, err = b.consent.GetAuthRequest(ctx, connect.NewRequest(&werbotv1.GetAuthRequestRequest{Id: id}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = b.consent.ApproveAuthRequest(ctx, connect.NewRequest(&werbotv1.ApproveAuthRequestRequest{Id: id}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.Zero(t, s.count(t, "SELECT count(*) FROM agent WHERE name = 'claude-code'"), "no agent for a refused client")
}
