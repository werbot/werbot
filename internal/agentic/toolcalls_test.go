package agentic_test

import (
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// agentPrincipal is the run token principal of run of agent in f's organization.
func agentPrincipal(f dbtest.Fixture, agent, run uuid.UUID) principal.Principal {
	p := f.Principal(f.MemberID)
	p.AgentID, p.RunID = &agent, &run
	return p
}

// toolCall is one stored agent_tool_call row.
type toolCall struct {
	Tool, Traceparent, Status string
	Arguments                 map[string]any
	Ended                     bool
}

func toolCallOf(t *testing.T, sys *pgxpool.Pool, id uuid.UUID) toolCall {
	t.Helper()
	var c toolCall
	require.NoError(t, sys.QueryRow(bg,
		"SELECT tool, traceparent, status, arguments, ended_at IS NOT NULL FROM agent_tool_call WHERE id = $1", id).
		Scan(&c.Tool, &c.Traceparent, &c.Status, &c.Arguments, &c.Ended))
	return c
}

func TestToolCalls(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4)
	p := agentPrincipal(f, agent, run)
	const trace = "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"

	id, err := svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: "ssh_exec",
		Arguments: map[string]any{"resource": "web", "command": "uptime"}, Traceparent: trace})
	require.NoError(t, err)
	assert.Equal(t, toolCall{Tool: "ssh_exec", Traceparent: trace, Status: "running",
		Arguments: map[string]any{"resource": "web", "command": "uptime"}}, toolCallOf(t, sys, id))

	require.NoError(t, svc.FinishToolCall(bg, p, id, "ok"))
	got := toolCallOf(t, sys, id)
	assert.Equal(t, "ok", got.Status)
	assert.True(t, got.Ended)
	assert.ErrorIs(t, svc.FinishToolCall(bg, p, id, "error"), apperr.ErrFailedPrecondition, "a finished call")
	assert.ErrorIs(t, svc.FinishToolCall(bg, p, id, "bogus"), apperr.ErrInvalidArgument, "unknown status")

	id, err = svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: "list_resources", Traceparent: "x"})
	require.NoError(t, err)
	assert.Equal(t, toolCall{Tool: "list_resources", Status: "running", Arguments: map[string]any{}}, toolCallOf(t, sys, id),
		"a traceparent outside W3C is stored empty")

	otherRun := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4)
	assert.ErrorIs(t, svc.FinishToolCall(bg, agentPrincipal(f, agent, otherRun), id, "ok"), apperr.ErrNotFound, "call of another run")
	human := f.Principal(f.MemberID)
	_, err = svc.RecordToolCall(bg, human, agentic.ToolCallInput{Tool: "ssh_exec"})
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied, "principal without a run")
	assert.ErrorIs(t, svc.FinishToolCall(bg, human, id, "ok"), apperr.ErrPermissionDenied, "principal without a run")
	other := dbtest.Seed(t, pool)
	foreign := agentPrincipal(other, agent, run)
	_, err = svc.RecordToolCall(bg, foreign, agentic.ToolCallInput{Tool: "ssh_exec"})
	assert.ErrorIs(t, err, apperr.ErrNotFound, "run of another organization")
	assert.ErrorIs(t, svc.FinishToolCall(bg, foreign, id, "ok"), apperr.ErrNotFound, "run of another organization")
	assert.Equal(t, "running", toolCallOf(t, sys, id).Status)

	for name, in := range map[string]agentic.ToolCallInput{
		"tool with a space":   {Tool: "ssh exec"},
		"empty tool":          {Tool: ""},
		"tool of 129":         {Tool: strings.Repeat("b", 129)},
		"arguments of 17 KiB": {Tool: "ssh_exec", Arguments: map[string]any{"command": strings.Repeat("x", 17<<10)}},
	} {
		_, err := svc.RecordToolCall(bg, p, in)
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, name)
	}

	exec(t, sys, `INSERT INTO agent_tool_call (org_id, run_id, tool, status)
		SELECT $1, $2, 'ssh_exec', 'ok' FROM generate_series(1, $3::int - 2)`, f.OrgID, run, agentic.MaxToolCallsPerRun)
	_, err = svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: "ssh_exec"})
	require.ErrorIs(t, err, agentic.ErrLimitExceeded, "call 1001 of a run")

	end(t, sys, otherRun, "1 minute")
	_, err = svc.RecordToolCall(bg, agentPrincipal(f, agent, otherRun), agentic.ToolCallInput{Tool: "ssh_exec"})
	require.ErrorIs(t, err, agentic.ErrRunNotActive, "ended run")
}

// A proxy tool name "<resource>__<tool>" is recorded: resources carry "-",
// upstream tools capitals and ".", and a name has up to 128 characters.
func TestToolCallProxyNames(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	p := agentPrincipal(f, agent, dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4))
	for _, tool := range []string{"my-jira__getIssue", "jira__search.v2", "jira__" + strings.Repeat("x", 122)} {
		id, err := svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: tool})
		require.NoError(t, err, tool)
		assert.Equal(t, tool, toolCallOf(t, sys, id).Tool)
	}
	for _, tool := range []string{"jira__" + strings.Repeat("x", 123), "jira__get issue"} {
		_, err := svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: tool})
		assert.ErrorIs(t, err, apperr.ErrInvalidArgument, tool)
	}
}

func TestToolCallSource(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4)
	p := agentPrincipal(f, agent, run)
	source := func(id uuid.UUID) (s string) {
		require.NoError(t, sys.QueryRow(bg, "SELECT source FROM agent_tool_call WHERE id = $1", id).Scan(&s))
		return s
	}

	id, err := svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: "ssh_exec", Source: "server"})
	require.NoError(t, err)
	assert.Equal(t, "server", source(id))
	id, err = svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: "ssh_exec"})
	require.NoError(t, err)
	assert.Equal(t, "client", source(id), "empty is client")
	_, err = svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: "ssh_exec", Source: "x"})
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)

	res, err := agentic.NewHandler(svc, nil).RecordToolCall(principal.With(bg, p), req(&werbotv1.RecordToolCallRequest{Tool: "ssh_exec"}))
	require.NoError(t, err)
	assert.Equal(t, "client", source(uuid.MustParse(res.Msg.GetId())), "RPC is always client")
}

// Concurrent calls of a run one below MaxToolCallsPerRun: exactly one is
// recorded (the gate's lock and the insert's count after it).
func TestToolCallLimitConcurrent(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4)
	p := agentPrincipal(f, agent, run)
	exec(t, sys, `INSERT INTO agent_tool_call (org_id, run_id, tool, status)
		SELECT $1, $2, 'ssh_exec', 'ok' FROM generate_series(1, $3::int - 1)`, f.OrgID, run, agentic.MaxToolCallsPerRun)

	var ok, limited atomic.Int32
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			_, err := svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: "ssh_exec"})
			switch {
			case err == nil:
				ok.Add(1)
			case errors.Is(err, agentic.ErrLimitExceeded):
				limited.Add(1)
			default:
				assert.NoError(t, err)
			}
		})
	}
	wg.Wait()
	assert.Equal(t, int32(1), ok.Load())
	assert.Equal(t, int32(7), limited.Load())
	var n int
	require.NoError(t, sys.QueryRow(bg, "SELECT count(*) FROM agent_tool_call WHERE run_id = $1", run).Scan(&n))
	assert.Equal(t, agentic.MaxToolCallsPerRun, n)
}

// Two concurrent finishes of one call: one ends it, the other is
// ErrFailedPrecondition; the first status stays.
func TestFinishToolCallConcurrent(t *testing.T) {
	svc, pool, f := newTestService(t)
	sys := dbtest.SystemPool(t, pool)
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4)
	p := agentPrincipal(f, agent, run)
	for range 5 {
		id, err := svc.RecordToolCall(bg, p, agentic.ToolCallInput{Tool: "ssh_exec"})
		require.NoError(t, err)
		errs := make(chan error, 2)
		var wg sync.WaitGroup
		for _, status := range []string{"ok", "error"} {
			wg.Go(func() { errs <- svc.FinishToolCall(bg, p, id, status) })
		}
		wg.Wait()
		close(errs)
		var done, refused int
		for err := range errs {
			switch {
			case err == nil:
				done++
			case errors.Is(err, apperr.ErrFailedPrecondition):
				refused++
			default:
				assert.NoError(t, err)
			}
		}
		assert.Equal(t, 1, done)
		assert.Equal(t, 1, refused)
		got := toolCallOf(t, sys, id)
		assert.True(t, got.Ended)
		assert.Contains(t, []string{"ok", "error"}, got.Status)
	}
}
