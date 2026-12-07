package app

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver"
)

// TestE2EStdioRequestAccessTicket: werbot mcp's request_access stores the
// ticket it names on the request, as the server normalizes it; an invalid
// key is refused with the server's text and stores nothing.
func TestE2EStdioRequestAccessTicket(t *testing.T) {
	s, srv, p := agentStack(t)
	s.addAdmin(t, "dave")
	_, err := signIn(t, s.url, "alice@example.com").pols.CreateApprovalPolicy(context.Background(),
		connect.NewRequest(&werbotv1.CreateApprovalPolicyRequest{Name: "agents", Mode: "manual",
			ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: []string{srv.String()}}, Requesters: &werbotv1.Subjects{AllAgents: true}}))
	require.NoError(t, err)
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})
	const requests = "SELECT count(*) FROM approval WHERE kind = 'access'"

	res := m.call(t, "request_access", map[string]any{"resource": "srv", "reason": "deploy", "ticket": " OPS-12 "})
	require.False(t, res.IsError, toolText(res))
	assert.Equal(t, 1, s.count(t, requests+" AND ticket = 'OPS-12'"), "the ticket is stored trimmed")

	res = m.call(t, "request_access", map[string]any{"resource": "srv", "reason": "deploy", "ticket": "OPS 12"})
	require.True(t, res.IsError)
	assert.Contains(t, toolText(res), "invalid ticket key")
	assert.Equal(t, 1, s.count(t, requests), "a refused key stores no request")
}
