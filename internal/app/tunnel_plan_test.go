package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// plan inserts an approved plan of run with one step on resource for sha
// with decision, expiring in ttl seconds (negative: expired).
func (e writeEnv) plan(t *testing.T, run, resource uuid.UUID, sha []byte, status, decision string, ttl int) (id uuid.UUID) {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, e.sys.QueryRow(ctx, `INSERT INTO approval (org_id, kind, requester_user_id, agent_run_id, status, decided_at, expires_at)
		VALUES ($1, 'plan', $2, $3, $4::text, CASE WHEN $4::text = 'pending' THEN NULL ELSE now() END, now() + make_interval(secs => $5))
		RETURNING id`, e.f.OrgID, e.f.MemberID, run, status, ttl).Scan(&id))
	_, err := e.sys.Exec(ctx, `INSERT INTO approval_plan_step (approval_id, idx, org_id, resource_id, text, sha256, classes, decision)
		VALUES ($1, 0, $2, $3, 'UPDATE t SET a = 1', $4, '{write}', $5)`, id, e.f.OrgID, resource, sha, decision)
	require.NoError(t, err)
	return id
}

// A plan approval covers the write of its step: approved, unexpired, of the
// session's run and resource, the step needing an approval and the same
// SHA-256, through any instance of the pool. Every other plan is "write not
// approved"; a command approval keeps its own instance check.
func TestWriteCredentialPlan(t *testing.T) {
	e := newWriteEnv(t)
	ctx := context.Background()
	write := func(approval uuid.UUID, sha []byte) error {
		sec, err := e.d.Credentials.WriteCredential(ctx, e.gw, e.session, approval, sha)
		if err == nil && !bytes.Equal(sec.Value, primaryPW) {
			t.Fatal("a covered write did not get the primary credential")
		}
		if err != nil && bytes.Contains([]byte(err.Error()), primaryPW) {
			t.Fatal("a refusal carries the credential")
		}
		return err
	}
	require.NoError(t, write(e.plan(t, e.runID, e.pg, e.sha[:], "approved", "approval", 3600), e.sha[:]))

	_, otherRun := e.run(t, e.f.MemberID, "a2", 10)
	other := sha256.Sum256([]byte("DELETE FROM t"))
	for name, id := range map[string]uuid.UUID{
		"an allowed step":      e.plan(t, e.runID, e.pg, e.sha[:], "approved", "allow", 3600),
		"a denied step":        e.plan(t, e.runID, e.pg, e.sha[:], "approved", "deny", 3600),
		"another statement":    e.plan(t, e.runID, e.pg, other[:], "approved", "approval", 3600),
		"another resource":     e.plan(t, e.runID, e.f.ResourceID, e.sha[:], "approved", "approval", 3600),
		"another run":          e.plan(t, otherRun, e.pg, e.sha[:], "approved", "approval", 3600),
		"a pending plan":       e.plan(t, e.runID, e.pg, e.sha[:], "pending", "approval", 3600),
		"a denied plan":        e.plan(t, e.runID, e.pg, e.sha[:], "denied", "approval", 3600),
		"an expired plan":      e.plan(t, e.runID, e.pg, e.sha[:], "approved", "approval", -1),
		"a command, elsewhere": e.approval(t, e.runID, e.pg, e.f.OtherInstanceID, e.sha[:], "approved", 0),
	} {
		t.Run(name, func(t *testing.T) {
			wantConnect(t, write(id, e.sha[:]), connect.CodePermissionDenied, "write not approved")
		})
	}
}

// ByWebTicket answers an exec or stream ticket of an agent run with the
// ticket's command, target, run and tool call, and the run's agent as the
// user's: only while the run may act and only when the ticket's user
// sponsors it. Every other run is NotFound.
func TestByWebTicketAgentRun(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	f.OnlineInstance(t, pool, f.InstanceID, "ssh")
	sessions := session.New(pool)
	agents := agentic.New(pool, &dbtest.Mails{}, agentic.Config{})
	users := tunnelUsers{ids: identity.New(pool, nil, identity.Config{}), agents: agents, sessions: sessions}
	agent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude")
	run := dbtest.AgentRun(t, pool, f.OrgID, agent, 10, 4)
	p := f.Principal(f.MemberID)
	p.AgentID, p.RunID = &agent, &run
	call := uuid.New()
	tk, err := sessions.CreateInternalTicket(ctx, p, session.InternalTicket{Mode: "exec", Resource: "web", Command: "uname", ToolCallID: &call}, uuid.New())
	require.NoError(t, err)

	u, wt, err := users.ByWebTicket(ctx, f.OrgID, tk.InstanceID, tk.ID)
	require.NoError(t, err)
	assert.Equal(t, f.MemberID, u.ID)
	require.NotNil(t, u.Agent)
	assert.Equal(t, agent, u.Agent.AgentID)
	assert.Equal(t, run, u.Agent.RunID)
	assert.Equal(t, tunnel.WebTicket{Mode: "exec", Resource: "web", Command: "uname", AgentRunID: &run, ToolCallID: &call}, wt)

	byTicket := func(name string) {
		_, _, err := users.ByWebTicket(ctx, f.OrgID, tk.InstanceID, tk.ID)
		require.ErrorIs(t, err, apperr.ErrNotFound, name)
	}
	exec := func(sql string, args ...any) {
		_, err := sys.Exec(ctx, sql, args...)
		require.NoError(t, err)
	}
	exec("UPDATE stream_ticket SET user_id = $1 WHERE id = $2", f.OwnerID, tk.ID)
	byTicket("a ticket of a user who does not sponsor the run")
	exec("UPDATE stream_ticket SET user_id = $1 WHERE id = $2", f.MemberID, tk.ID)
	exec("UPDATE agent SET status = 'frozen' WHERE id = $1", agent)
	byTicket("a frozen agent")
	exec("UPDATE agent SET status = 'active' WHERE id = $1", agent)
	exec("UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = 'ended_by_user' WHERE id = $1", run)
	byTicket("an ended run")
}
