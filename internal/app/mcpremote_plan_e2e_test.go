package app

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/mcpserver"
	"github.com/werbot/werbot/internal/mcpserver/dbquery"
)

// planRules make "hostname" a write, ask an approval for every agent write
// on resources and let the admin dave approve; the gateway snapshot holds
// them once denyDestructive refuses on srv.
func (s *stack) planRules(t *testing.T, srv uuid.UUID, resources ...uuid.UUID) jitClients {
	t.Helper()
	approver := s.addAdmin(t, "dave")
	s.classRule(t, "hostname", "write")
	ids := []string{srv.String()}
	for _, r := range resources {
		ids = append(ids, r.String())
	}
	_, err := s.api.pol.CreateCommandRule(context.Background(), connect.NewRequest(&werbotv1.CreateCommandRuleRequest{
		Name: "agent-writes", Effect: "approval", Classes: []string{"write"}, Subjects: &werbotv1.Subjects{AllAgents: true},
		ResourceSelector: &werbotv1.ResourceSelector{ResourceIds: ids}}))
	require.NoError(t, err)
	requestPolicy(t, signIn(t, s.url, "alice@example.com"), "agent-steps", false, append(resources, srv)...)
	s.denyDestructive(t, srv)
	return approver
}

// planOutput is the result of propose_plan.
type planOutput struct {
	Status     string `json:"status"`
	ApprovalID string `json:"approval_id"`
	Steps      []struct {
		Resource, Text, Decision string
	} `json:"steps"`
}

// propose calls propose_plan with steps and returns its result.
func (m *mcpClient) propose(t *testing.T, steps ...map[string]any) planOutput {
	t.Helper()
	res := m.call(t, "propose_plan", map[string]any{"reason": "deploy", "steps": steps})
	require.False(t, res.IsError, toolText(res))
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out planOutput
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

// commandApprovals counts the command approvals.
func (s *stack) commandApprovals(t *testing.T) int {
	t.Helper()
	return s.count(t, "SELECT count(*) FROM approval WHERE kind = 'command'")
}

// TestE2ERemoteMCPPlan: a plan proposed through replica B and approved by
// dave on replica A covers its steps that needed an approval, by exact
// canonical text: the ssh command and the postgres write run without a new
// approval (the write with the primary credential); a command or a query
// outside the plan asks for a new approval; a step the policy denied stays denied.
func TestE2ERemoteMCPPlan(t *testing.T) {
	tg := newPGTarget(t) // before the stack: it drops after replica B and the gateway stopped
	s, srv, r := remoteStack(t)
	db := s.addDB(t, tg)
	_, _, err := s.startGateway(t, s.token)
	require.NoError(t, err)
	s.readonlyStatus(t, db, "ok")
	dave := s.planRules(t, srv, db) // its snapshot wait also brings the verified credential
	c := r.connect(t)

	const update = "UPDATE orders SET note = current_user WHERE id = 1"
	plan := c.propose(t, map[string]any{"resource": "srv", "command": "hostname"}, map[string]any{"resource": "srv", "command": "rm -rf /"},
		map[string]any{"resource": "db", "query": update})
	require.Equal(t, "pending_approval", plan.Status)
	require.Len(t, plan.Steps, 3)
	assert.Equal(t, []string{"approval", "deny", "approval"}, []string{plan.Steps[0].Decision, plan.Steps[1].Decision, plan.Steps[2].Decision})
	assert.Equal(t, "-- database: "+tg.cfg.GetDatabase()+"\n"+update, plan.Steps[2].Text, "the gateway's approval text")
	_, err = dave.req.Approve(context.Background(), connect.NewRequest(&werbotv1.ApproveRequest{Id: plan.ApprovalID}))
	require.NoError(t, err)

	before := s.commandApprovals(t)
	out := c.exec(t, "hostname")
	assertExec(t, "ok", out, "a planned command")
	assert.Equal(t, "target\n", out.Stdout)
	assert.Equal(t, dbquery.StatusOK, c.query(t, update).Status)
	assert.Equal(t, tg.cfg.GetUsername(), tg.note(t, 1), "the planned write runs as the primary role")
	assert.Equal(t, before, s.commandApprovals(t), "planned steps ask no new approval")
	assertExec(t, "denied", c.exec(t, "rm -rf /"), "a denied step stays denied")

	deny := func(id string) error {
		_, err := dave.req.Deny(context.Background(), connect.NewRequest(&werbotv1.DenyRequest{Id: id}))
		return err
	}
	done := make(chan mcpserver.ExecOutput, 1)
	go func() { done <- c.exec(t, "touch /tmp/x") }()
	require.NoError(t, deny(s.pendingCommand(t)))
	select {
	case out := <-done:
		assertExec(t, "denied", out, "a command outside the plan asks for an approval")
	case <-time.After(10 * time.Second):
		t.Fatal("the held command did not end within 10s of the decision")
	}
	s.decideQuery(t, c.mcpClient, update+" ", deny, dbquery.StatusDenied) // another text: a new approval
}

// TestE2EStdioPlan: werbot mcp proposes a plan, dave approves it, and its
// step runs without a new approval; the tool calls are of source client.
func TestE2EStdioPlan(t *testing.T) {
	s, srv, p := agentStack(t)
	dave := s.planRules(t, srv)
	m := s.startMCP(t, mcpserver.Options{Profile: p, Agent: "e2e"})

	plan := m.propose(t, map[string]any{"resource": "srv", "command": "hostname"})
	require.Equal(t, "pending_approval", plan.Status)
	_, err := dave.req.Approve(context.Background(), connect.NewRequest(&werbotv1.ApproveRequest{Id: plan.ApprovalID}))
	require.NoError(t, err)
	before := s.commandApprovals(t)
	out := m.exec(t, "hostname")
	assertExec(t, "ok", out, "a planned command")
	assert.Equal(t, "target\n", out.Stdout)
	assert.Equal(t, before, s.commandApprovals(t), "the planned step asks no new approval")

	run := s.agentRun(t)
	assert.Equal(t, 2, s.count(t, "SELECT count(*) FROM agent_tool_call WHERE run_id = $1 AND source = 'client'", run))
	assert.Equal(t, 0, s.count(t, "SELECT count(*) FROM agent_tool_call WHERE run_id = $1 AND source <> 'client'", run))
}
