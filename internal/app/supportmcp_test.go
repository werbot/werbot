package app

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/mcpremote"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// tokenOf is a mcpremote.TokenVerifier that takes every token for t.
type tokenOf struct{ t mcpremote.Token }

func (v tokenOf) VerifyAccessToken(context.Context, string) (mcpremote.Token, error) { return v.t, nil }

// TestSupportMCPSession: /mcp runs nothing for support, although an agent, a client
// session and a live run of theirs are in the database, and starts no run. The same
// call of a member of the customer is served.
func TestSupportMCPSession(t *testing.T) {
	s := newSupportServices(t)
	logger := slog.New(slog.DiscardHandler)
	call := func(user uuid.UUID, name string, live bool) string {
		agent := dbtest.Agent(t, s.pool, s.f.OrgID, user, name)
		session := s.f.MCPSession(t, s.pool, user, agent)
		if live {
			run := dbtest.AgentRun(t, s.pool, s.f.OrgID, agent, 100, 4)
			s.exec(t, "UPDATE agent_run SET cli_session_id = $1 WHERE id = $2", session, run)
		}
		cfg := mcpremote.Config{PublicURL: testPublicURL, WebURL: testPublicURL,
			Allow: func(context.Context, string, int, time.Duration) (bool, error) { return true, nil }}
		mcpHandler := mcpremote.Handler(cfg, tokenOf{mcpremote.Token{OrgID: s.f.OrgID, UserID: user, CLISessionID: session, AgentID: agent,
			Audience: mcpremote.Resource(testPublicURL), ClientKind: "cimd", Scopes: []string{"mcp"}, Expiry: time.Now().Add(time.Hour)}},
			mcpRuns{s.d.Agents, s.d.Identity}, s.d.Relay, remoteAPI(s.d, logger), logger)
		srv := httptest.NewServer(withMCP(mcpHandler, http.NotFoundHandler()))
		defer func() { srv.Close(); _ = mcpHandler.Close() }()
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil).Connect(t.Context(),
			&mcp.StreamableClientTransport{Endpoint: srv.URL + mcpPath, DisableStandaloneSSE: true, HTTPClient: &http.Client{Transport: bearerTransport("x")}}, nil)
		require.NoError(t, err)
		defer func() { _ = cs.Close() }()
		res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "run_status", Arguments: map[string]any{}})
		require.NoError(t, err)
		if !res.IsError {
			return ""
		}
		return toolText(res)
	}
	runs := func() int { return countRows(t, s.sys, "SELECT count(*) FROM agent_run") }

	assert.Empty(t, call(s.f.AdminID, "new", false), "control")
	assert.Empty(t, call(s.f.AdminID, "live", true), "control")
	const refusal = "agents are not allowed for support access: permission denied"
	before := runs()
	assert.Contains(t, call(s.staff, "new", false), refusal)
	assert.Equal(t, before, runs(), "no run")
	assert.Contains(t, call(s.staff, "live", true), refusal)
}

// TestSupportHasNoAgent: nobody creates an agent for support, not the token exchange, the
// consent to a client nor a manager of the customer, and an agent that is there starts
// no run. Members have theirs as before, and B too.
func TestSupportHasNoAgent(t *testing.T) {
	s := newSupportServices(t)
	b := dbtest.Seed(t, s.pool)
	ctx := t.Context()
	a := oauthAgents{s.d.Agents, slog.New(slog.DiscardHandler)}
	agents := func() int { return countRows(t, s.sys, "SELECT count(*) FROM agent") }
	create := func(sponsor uuid.UUID) error {
		_, err := s.d.Agents.CreateAgent(ctx, s.f.Principal(s.f.OwnerID), agentic.CreateAgentInput{Name: "made", SponsorID: &sponsor})
		return err
	}
	exchange := func(org, sponsor uuid.UUID, name string) error {
		_, _, _, err := a.StartAgentRun(ctx, org, sponsor, name, "claude-code", "", nil)
		return err
	}
	consent := func(org, sponsor uuid.UUID) error {
		_, err := a.EnsureAgent(ctx, org, sponsor, "Claude Code")
		return err
	}
	require.NoError(t, create(s.f.MemberID))
	require.NoError(t, exchange(s.f.OrgID, s.f.MemberID, "exchanged"))
	require.NoError(t, consent(s.f.OrgID, s.f.MemberID))
	require.NoError(t, exchange(b.OrgID, b.MemberID, "exchanged"))

	before := agents()
	events := countRows(t, s.sys, "SELECT count(*) FROM audit_event")
	require.ErrorIs(t, create(s.staff), apperr.ErrPermissionDenied)
	require.ErrorIs(t, exchange(s.f.OrgID, s.staff, "exchanged"), apperr.ErrPermissionDenied)
	require.ErrorIs(t, consent(s.f.OrgID, s.staff), apperr.ErrPermissionDenied)
	assert.Equal(t, []int{before, events}, []int{agents(), countRows(t, s.sys, "SELECT count(*) FROM audit_event")})

	dbtest.Agent(t, s.pool, s.f.OrgID, s.staff, "there")
	dbtest.Agent(t, s.pool, s.f.OrgID, s.staff, mcpserver.AgentName("", "Claude Code"))
	require.ErrorIs(t, consent(s.f.OrgID, s.staff), apperr.ErrPermissionDenied)
	require.NoError(t, consent(s.f.OrgID, s.f.MemberID), "control: an agent that is there")
	require.ErrorIs(t, exchange(s.f.OrgID, s.staff, "there"), apperr.ErrPermissionDenied)
	s.expire(t)
	require.ErrorIs(t, create(s.staff), apperr.ErrPermissionDenied)
	require.ErrorIs(t, consent(s.f.OrgID, s.staff), apperr.ErrPermissionDenied)
	require.ErrorIs(t, exchange(s.f.OrgID, s.staff, "there"), apperr.ErrPermissionDenied)
	assert.Zero(t, countRows(t, s.sys, "SELECT count(*) FROM agent_run WHERE sponsor_user_id = $1", s.staff))
}
