package agentic_test

import (
	"context"
	"encoding/json"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// fakeProxyTools answers every principal with tools and records them.
type fakeProxyTools struct {
	tools []agentic.ProxyTool
	seen  []principal.Principal
}

func (f *fakeProxyTools) ListProxyTools(_ context.Context, p principal.Principal) ([]agentic.ProxyTool, error) {
	f.seen = append(f.seen, p)
	return f.tools, nil
}

// ListProxyTools answers a run token with the adapter's tools as they are;
// a person's token is PermissionDenied "agent token required" and never
// reaches the adapter; no principal is Unauthenticated.
func TestListProxyToolsHandler(t *testing.T) {
	f := &fakeProxyTools{tools: []agentic.ProxyTool{{Resource: "jira", Name: "get_issue", Description: "Read an issue",
		InputSchema: json.RawMessage(`{"type":"object"}`), Classes: []string{"read"}},
		{Resource: "jira", Name: "delete_issue", InputSchema: json.RawMessage(`{"type":"object"}`), Classes: []string{"opaque"}, RequiresApproval: true}}}
	h := agentic.NewHandler(nil, f)
	agent, run := uuid.New(), uuid.New()
	p := principal.Principal{UserID: uuid.New(), OrgID: uuid.New(), Role: "member", AgentID: &agent, RunID: &run}

	res, err := h.ListProxyTools(principal.With(bg, p), req(&werbotv1.ListProxyToolsRequest{}))
	require.NoError(t, err)
	assert.Equal(t, []*werbotv1.ProxyTool{
		{Resource: "jira", Name: "get_issue", Description: "Read an issue", InputSchemaJson: `{"type":"object"}`, Classes: []string{"read"}},
		{Resource: "jira", Name: "delete_issue", InputSchemaJson: `{"type":"object"}`, Classes: []string{"opaque"}, RequiresApproval: true},
	}, res.Msg.GetTools())
	assert.Equal(t, []principal.Principal{p}, f.seen)

	person := p
	person.AgentID, person.RunID = nil, nil
	_, err = h.ListProxyTools(principal.With(bg, person), req(&werbotv1.ListProxyToolsRequest{}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.ErrorContains(t, err, "agent token required")
	_, err = h.ListProxyTools(bg, req(&werbotv1.ListProxyToolsRequest{}))
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	assert.Len(t, f.seen, 1, "only the run token reached the adapter")
}

// A run token reaches ListProxyTools only while its run is active.
func TestListProxyToolsNeedsActiveRun(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4)
	p := f.Principal(f.MemberID)
	p.AgentID, p.RunID = &agent, &run
	ctx := principal.With(bg, p)
	require.True(t, agentic.AgentProcedures[werbotv1connect.AgentServiceListProxyToolsProcedure])
	require.NoError(t, callThrough(ctx, svc, werbotv1connect.AgentServiceListProxyToolsProcedure))
	end(t, sys, run, "1 second")
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(callThrough(ctx, svc, werbotv1connect.AgentServiceListProxyToolsProcedure)))
}
