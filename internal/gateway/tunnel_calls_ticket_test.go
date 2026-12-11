package gateway

import (
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// Input class "agent of a stream ticket": an exec or stream ticket is taken
// only with the agent of exactly its run, sponsored by the ticket user; a
// terminal, observe or moderate ticket only without an agent. Both lookups of a web
// identity hold to it; the certificate path is TestAuthenticateAgentCertFields.
func TestAuthenticateUserTicketAgent(t *testing.T) {
	agent, run, tool := uuid.New(), uuid.New(), uuid.New()
	own := &gatewayv1.AgentInfo{AgentId: agent.String(), RunId: run.String(), SponsorUserId: testUserID.String(),
		Limits: &gatewayv1.AgentLimits{MaxRows: 5}}
	exec := &gatewayv1.WebTicket{Mode: "exec", Kind: "exec", Resource: "db", Command: "uname", AgentRunId: run.String(),
		ToolCallId: tool.String(), ClientIp: "192.0.2.1"}
	f := &webTunnel{answer: &gatewayv1.AuthenticateUserResponse{UserId: testUserID.String(), Login: "alice", Web: exec, Agent: own}}
	c := newWebTunnel(t, f)
	id := Identity{Method: "web-ticket", Value: uuid.NewString()}
	ip := netip.MustParseAddr("192.0.2.1")

	u, err := c.AuthenticateUser(t.Context(), id, ip)
	require.NoError(t, err)
	require.NotNil(t, u.Agent)
	assert.Equal(t, agent, u.Agent.ID)
	assert.Equal(t, run, u.Agent.RunID)
	assert.Equal(t, 5, u.Agent.Limits.MaxRows)
	require.NotNil(t, u.Ticket)
	assert.Equal(t, WebTicket{Mode: "exec", Kind: KindExec, Resource: "db", Command: "uname", ToolCall: tool,
		ClientIP: netip.MustParseAddr("192.0.2.1")}, *u.Ticket)
	wu, wt, err := c.AuthenticateWebTicket(t.Context(), uuid.New())
	require.NoError(t, err)
	assert.Equal(t, run, wu.Agent.RunID)
	assert.Equal(t, *u.Ticket, wt)

	other := uuid.NewString()
	stream := &gatewayv1.WebTicket{Mode: "stream", Kind: "stream", Resource: "db", AgentRunId: run.String(), ClientIp: "192.0.2.1"}
	terminal := &gatewayv1.WebTicket{Mode: "web", Kind: "terminal", Resource: "db", ClientIp: "192.0.2.1"}
	observe := &gatewayv1.WebTicket{Mode: "observe", SessionId: uuid.NewString(), ClientIp: "192.0.2.1"}
	moderate := &gatewayv1.WebTicket{Mode: "moderate", SessionId: uuid.NewString(), ClientIp: "192.0.2.1"}
	for name, tc := range map[string]struct {
		web   *gatewayv1.WebTicket
		agent *gatewayv1.AgentInfo
	}{
		"exec without agent":       {web: exec},
		"agent of another run":     {web: exec, agent: &gatewayv1.AgentInfo{AgentId: agent.String(), RunId: other, SponsorUserId: testUserID.String()}},
		"agent of another sponsor": {web: stream, agent: &gatewayv1.AgentInfo{AgentId: agent.String(), RunId: run.String(), SponsorUserId: other}},
		"ticket without run":       {web: &gatewayv1.WebTicket{Mode: "exec", Kind: "exec", ClientIp: "192.0.2.1"}, agent: &gatewayv1.AgentInfo{SponsorUserId: testUserID.String()}},
		"invalid agent id":         {web: stream, agent: &gatewayv1.AgentInfo{AgentId: "x", RunId: run.String(), SponsorUserId: testUserID.String()}},
		"terminal with agent":      {web: terminal, agent: own},
		"observe with agent":       {web: observe, agent: own},
		"moderate with agent":      {web: moderate, agent: own},
		"unknown mode":             {web: &gatewayv1.WebTicket{Mode: "shell", ClientIp: "192.0.2.1"}},
	} {
		f.mu.Lock()
		f.answer.Web, f.answer.Agent = tc.web, tc.agent
		f.mu.Unlock()
		_, err := c.AuthenticateUser(t.Context(), id, ip)
		require.ErrorIs(t, err, errTicketAgent, name)
		_, _, err = c.AuthenticateWebTicket(t.Context(), uuid.New())
		require.ErrorIs(t, err, errTicketAgent, name)
	}

	f.mu.Lock()
	f.answer.Web, f.answer.Agent = stream, own
	f.mu.Unlock()
	u, err = c.AuthenticateUser(t.Context(), id, ip)
	require.NoError(t, err, "a stream ticket with its run's agent")
	assert.Equal(t, KindStream, u.Ticket.Kind)
	f.mu.Lock()
	f.answer.Web, f.answer.Agent = terminal, nil
	f.mu.Unlock()
	u, err = c.AuthenticateUser(t.Context(), id, ip)
	require.NoError(t, err, "a terminal ticket of a person")
	assert.Nil(t, u.Agent)
	f.mu.Lock()
	f.answer.Web, f.answer.Agent = moderate, nil
	f.mu.Unlock()
	wu, wt, err = c.AuthenticateWebTicket(t.Context(), uuid.New())
	require.NoError(t, err, "a moderate ticket of a person")
	assert.Nil(t, wu.Agent)
	assert.Equal(t, "moderate", wt.Mode)
}
