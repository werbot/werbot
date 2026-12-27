package app

import (
	"context"
	"crypto/rand"
	"errors"
	"log/slog"
	"net/netip"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/connector"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/sshca"
	"github.com/werbot/werbot/internal/tunnel"
)

// agentStage is a stage-4 stack with a seeded organization and the tunnel adapters.
type agentStage struct {
	stage4
	f dbtest.Fixture
	d tunnel.Deps
}

func newAgentStage(t *testing.T) agentStage {
	t.Helper()
	pool, _ := dbtest.New(t)
	return agentStageOf(t, pool)
}

func agentStageOf(t *testing.T, pool *pgxpool.Pool) agentStage {
	t.Helper()
	s := stage4Of(t, pool, slog.New(slog.DiscardHandler))
	return agentStage{stage4: s, f: dbtest.Seed(t, s.pool), d: newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler))}
}

// run inserts an agent of sponsor and a running run of it with maxActions.
func (s agentStage) run(t *testing.T, sponsor uuid.UUID, name string, maxActions int) (agent, run uuid.UUID) {
	t.Helper()
	agent = dbtest.Agent(t, s.pool, s.f.OrgID, sponsor, name)
	return agent, dbtest.AgentRun(t, s.pool, s.f.OrgID, agent, maxActions, 4)
}

func (s agentStage) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := s.sys.Exec(context.Background(), sql, args...)
	require.NoError(t, err)
}

// certIdentity is a live CLI session of user with its login, as a certificate names it.
func (s agentStage) certIdentity(t *testing.T, user uuid.UUID) sshca.Identity {
	t.Helper()
	hash := make([]byte, 32)
	_, _ = rand.Read(hash)
	id := sshca.Identity{OrgID: s.f.OrgID, UserID: user}
	ctx := context.Background()
	require.NoError(t, s.sys.QueryRow(ctx, `INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
		VALUES ($1, $2, 'werbot-cli', $3, now() + interval '1 hour', now() + interval '1 day') RETURNING id`, s.f.OrgID, user, hash).Scan(&id.CLISessionID))
	require.NoError(t, s.sys.QueryRow(ctx, "SELECT login FROM users WHERE id = $1", user).Scan(&id.Login))
	return id
}

// An agent certificate authenticates only while its run may act, and only as
// the run's own agent and sponsor; a person's certificate has no agent.
func TestAuthenticateUserAgentCert(t *testing.T) {
	s := newAgentStage(t)
	agent, run := s.run(t, s.f.MemberID, "a1", 10)
	other, _ := s.run(t, s.f.MemberID, "a2", 10)
	id := s.certIdentity(t, s.f.MemberID)
	byCert := func(agentID, runID uuid.UUID) (tunnel.User, error) {
		c := id
		c.AgentID, c.RunID = &agentID, &runID
		return s.d.Users.ByCert(context.Background(), s.f.OrgID, c)
	}

	u, err := byCert(agent, run)
	require.NoError(t, err)
	assert.Equal(t, s.f.MemberID, u.ID)
	assert.Equal(t, agent, u.Agent.AgentID)
	assert.Equal(t, run, u.Agent.RunID)

	_, err = byCert(other, run)
	require.ErrorIs(t, err, apperr.ErrUnauthenticated, "another agent's certificate")
	_, err = byCert(agent, uuid.New())
	require.ErrorIs(t, err, apperr.ErrNotFound, "an unknown run")

	s.exec(t, "UPDATE agent_run SET status = 'ended', ended_at = now(), end_reason = 'client_exit' WHERE id = $1", run)
	_, err = byCert(agent, run)
	require.Error(t, err, "an ended run")

	u, err = s.d.Users.ByCert(context.Background(), s.f.OrgID, id)
	require.NoError(t, err)
	assert.Nil(t, u.Agent, "a person's certificate")
}

// startExec starts an exec session of user, of the agent run when set.
func (s agentStage) startExec(user uuid.UUID, run *uuid.UUID) (uuid.UUID, error) {
	return s.d.Sessions.Start(context.Background(), tunnel.SessionStart{OrgID: s.f.OrgID, GatewayID: s.f.GatewayID,
		InstanceID: s.f.InstanceID, UserID: user, ResourceID: s.f.ResourceID, ClientIP: netip.MustParseAddr("10.0.0.1"),
		Kind: "exec", Command: "ls", AgentRunID: run})
}

// sessionsOf counts the sessions of run.
func (s agentStage) sessionsOf(t *testing.T, run uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(context.Background(), "SELECT count(*) FROM session WHERE agent_run_id = $1", run).Scan(&n))
	return n
}

// An agent's session counts an action of its run in the start transaction; a
// refused action leaves no session: the limit is FailedPrecondition "agent
// limit exceeded"; an inactive run, another user's run and a run of no
// organization are FailedPrecondition "agent run is not active" (the run's
// state, never a policy denial the gateway counts).
func TestStartSessionCountsAction(t *testing.T) {
	s := newAgentStage(t)
	_, run := s.run(t, s.f.MemberID, "a1", 1)
	_, err := s.startExec(s.f.MemberID, &run)
	require.NoError(t, err)
	var actions int
	require.NoError(t, s.sys.QueryRow(context.Background(), "SELECT actions FROM agent_run WHERE id = $1", run).Scan(&actions))
	assert.Equal(t, 1, actions)

	_, err = s.startExec(s.f.MemberID, &run)
	assertFailedPrecondition(t, err, "agent limit exceeded")
	assert.Equal(t, 1, s.sessionsOf(t, run), "no session past the limit")

	_, paused := s.run(t, s.f.MemberID, "a2", 10)
	s.exec(t, "UPDATE agent_run SET status = 'paused' WHERE id = $1", paused)
	_, err = s.startExec(s.f.MemberID, &paused)
	assertFailedPrecondition(t, err, "agent run is not active")

	_, err = s.startExec(s.f.OtherMemberID, &paused)
	assertFailedPrecondition(t, err, "agent run is not active")
	foreign := uuid.New()
	_, err = s.startExec(s.f.MemberID, &foreign)
	assertFailedPrecondition(t, err, "agent run is not active")
	assert.Zero(t, s.sessionsOf(t, paused))

	_, err = s.startExec(s.f.MemberID, nil)
	require.NoError(t, err, "a person's session counts nothing")
}

// Input class "start of a run whose agent is frozen or locked": the refusal
// is FailedPrecondition "agent run is not active", which the gateway does not
// count toward the pause; the run counts no action.
func TestStartSessionLockedAgentNotDenial(t *testing.T) {
	s := newAgentStage(t)
	frozen, frozenRun := s.run(t, s.f.MemberID, "a1", 10)
	s.exec(t, "UPDATE agent SET status = 'frozen' WHERE id = $1", frozen)
	locked, lockedRun := s.run(t, s.f.MemberID, "a2", 10)
	s.exec(t, "INSERT INTO lock (org_id, target_type, target_id, reason) VALUES ($1, 'agent', $2, 'stop')", s.f.OrgID, locked)
	for _, run := range []uuid.UUID{frozenRun, lockedRun} {
		_, err := s.startExec(s.f.MemberID, &run)
		assertFailedPrecondition(t, err, "agent run is not active")
		assert.Zero(t, s.sessionsOf(t, run))
	}
}

func assertFailedPrecondition(t *testing.T, err error, msg string) {
	t.Helper()
	var ce *connect.Error
	require.True(t, errors.As(err, &ce), "connect error: %v", err)
	assert.Equal(t, connect.CodeFailedPrecondition, ce.Code())
	assert.Equal(t, msg, ce.Message())
}

// RecordDenial pauses the run at the fifth denial in a row and audits each as
// session.deny; a run of another organization is NotFound.
func TestRecordDenialRPC(t *testing.T) {
	s := newAgentStage(t)
	_, run := s.run(t, s.f.MemberID, "a1", 10)
	d := tunnel.AgentDenial{RunID: run, Resource: "web", Command: "rm -rf /", Classes: []string{"destructive"},
		Reasons: []string{"agent:baseline:dangerous"}}
	for i := range 5 {
		paused, err := s.d.Agents.RecordDenial(context.Background(), s.f.OrgID, d)
		require.NoError(t, err)
		assert.Equal(t, i == 4, paused, "denial %d", i+1)
	}
	var n int
	require.NoError(t, s.sys.QueryRow(context.Background(), `SELECT count(*) FROM audit_event
		WHERE action = 'session.deny' AND data->>'agent_run_id' = $1`, run.String()).Scan(&n))
	assert.Equal(t, 5, n)

	_, err := s.d.Agents.RecordDenial(context.Background(), dbtest.Org(t, s.pool), d)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}

// Only a start that is an allowed command ends a series of denials: a shell,
// an SFTP session and a database decide nothing when they open, nor does a
// site (TestHTTPRequestDenialsPauseRun).
func TestStartSessionResetsDenials(t *testing.T) {
	s := newAgentStage(t)
	for name, c := range map[string]struct {
		kind, command string
		left          int
	}{
		"exec":             {"exec", "ls", 0},
		"terminal-command": {"terminal", "ls", 0},
		"shell":            {"terminal", "", 4},
		"sftp":             {"exec", connector.SFTPCommand, 4},
		"database":         {"stream", "", 4},
	} {
		t.Run(name, func(t *testing.T) {
			_, run := s.run(t, s.f.MemberID, name, 10)
			s.exec(t, "UPDATE agent_run SET denials_in_row = 4 WHERE id = $1", run)
			_, err := s.d.Sessions.Start(context.Background(), tunnel.SessionStart{OrgID: s.f.OrgID, GatewayID: s.f.GatewayID,
				InstanceID: s.f.InstanceID, UserID: s.f.MemberID, ResourceID: s.f.ResourceID, ClientIP: netip.MustParseAddr("10.0.0.1"),
				Kind: c.kind, Command: c.command, AgentRunID: &run})
			require.NoError(t, err)
			var actions, denials int
			require.NoError(t, s.sys.QueryRow(context.Background(), "SELECT actions, denials_in_row FROM agent_run WHERE id = $1", run).Scan(&actions, &denials))
			assert.Equal(t, [2]int{1, c.left}, [2]int{actions, denials})
		})
	}
}

// A denial of the heartbeat, of a session's start or inside a session, is
// audited with the run and not counted, so it does not carry a series over the
// window; a counted one does.
func TestHeartbeatDenialKeepsNoSeries(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	_, run := s.run(t, s.f.MemberID, "a1", 10)
	count := func() (n int) {
		t.Helper()
		_, err := s.d.Agents.RecordDenial(ctx, s.f.OrgID, tunnel.AgentDenial{RunID: run, Resource: "web", Command: "rm -rf /"})
		require.NoError(t, err)
		require.NoError(t, s.sys.QueryRow(ctx, "SELECT denials_in_row FROM agent_run WHERE id = $1", run).Scan(&n))
		return n
	}
	session, err := s.startExec(s.f.MemberID, &run)
	require.NoError(t, err)
	count()
	assert.Equal(t, 2, count())
	s.exec(t, "SELECT werbot_month_partitions('audit_event', now() - interval '1 day', now())")
	s.exec(t, "UPDATE audit_event SET created_at = created_at - interval '11 minutes' WHERE action = 'session.deny'")
	start := tunnel.Denial{UserID: &s.f.MemberID, Resource: "web", Kind: "exec", Target: "rm -rf /", Reason: "denied", AgentRunID: &run}
	inside := start
	inside.SessionID = &session
	require.NoError(t, s.d.Sessions.Deny(ctx, s.f.OrgID, []tunnel.Denial{start, inside}))
	var starts, insides int
	require.NoError(t, s.sys.QueryRow(ctx, `SELECT count(*) FILTER (WHERE action = 'session.deny'),
		count(*) FILTER (WHERE action = 'session.command_denied') FROM audit_event
		WHERE data->>'agent_run_id' = $1`, run.String()).Scan(&starts, &insides))
	require.Equal(t, [2]int{3, 1}, [2]int{starts, insides}, "the heartbeat denials name the run too")
	assert.Equal(t, 1, count())
	assert.Equal(t, 2, count())
}
