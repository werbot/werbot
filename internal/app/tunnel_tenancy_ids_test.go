package app

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
)

// The other ids of StartSession and those of a heartbeat, for planeDecisions.

// startPlane starts a server for the organizations of newPlaneOrg.
func startPlane(t *testing.T) *supportServer {
	t.Helper()
	pool, dbURL := dbtest.New(t)
	return &supportServer{lifeServer: &lifeServer{pool: pool, sys: dbtest.SystemPool(t, pool), base: startWithOptions(t, dbURL, Options{}).api}}
}

// startSession opens a session of the owner on resource through the gateway of o.
func (o *planeOrg) startSession(t *testing.T, resource, kind string) string {
	t.Helper()
	res, err := o.gw.client.StartSession(t.Context(), connect.NewRequest(&gatewayv1.StartSessionRequest{
		UserId: o.alice, ResourceId: resource, ClientIp: "127.0.0.1", Kind: kind}))
	require.NoError(t, err)
	return res.Msg.GetSessionId()
}

// startNaming starts session m of the owner of o on the ssh resource and tells whether
// the session has id in column.
func (o *planeOrg) startNaming(t *testing.T, column, id string, m *gatewayv1.StartSessionRequest) (string, error) {
	t.Helper()
	m.UserId, m.ResourceId, m.ClientIp = o.alice, o.ssh, "127.0.0.1"
	res, err := o.gw.client.StartSession(t.Context(), connect.NewRequest(m))
	if err != nil {
		return "", err
	}
	if o.count(t, "SELECT count(*) FROM session WHERE id = $1 AND "+column+" = $2", res.Msg.GetSessionId(), id) == 1 {
		return "linked", nil
	}
	return "not linked", nil
}

var sessionOfRun = foreignCase{answer: "linked", code: connect.CodeFailedPrecondition, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	return owner.run, func(o *planeOrg, id string) (string, error) {
		return o.startNaming(t, "agent_run_id", id, &gatewayv1.StartSessionRequest{Kind: "exec", Command: "ls", AgentRunId: id})
	}
}}

var sessionOfParent = foreignCase{answer: "linked", code: connect.CodeNotFound, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	return owner.startSession(t, owner.ssh, "terminal"), func(o *planeOrg, id string) (string, error) {
		return o.startNaming(t, "parent_id", id, &gatewayv1.StartSessionRequest{Kind: "exec", Command: "ls", ParentSessionId: id})
	}
}}

var sessionOfApp = foreignCase{answer: "linked", code: connect.CodePermissionDenied, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	var id string
	require.NoError(t, owner.sys.QueryRow(t.Context(), `INSERT INTO app_session (org_id, user_id, resource_id, gateway_id, token_hash, user_session_id, expires_at)
		SELECT org_id, user_id, $2, $3, sha256(gen_random_uuid()::text::bytea), id, now() + interval '1 hour' FROM user_session WHERE org_id = $1 RETURNING id`,
		owner.org, owner.ssh, owner.gatewayID).Scan(&id))
	return id, func(o *planeOrg, id string) (string, error) {
		return o.startNaming(t, "app_session_id", id, &gatewayv1.StartSessionRequest{Kind: "http", Front: "https", AppSessionId: id})
	}
}}

// loginByCert names the CLI session of a certificate, with its user and login.
var loginByCert = foreignCase{answer: "found", code: connect.CodeNotFound, object: func(t *testing.T, owner *planeOrg) (string, planeCall) {
	var id, login string
	require.NoError(t, owner.sys.QueryRow(t.Context(), `WITH u AS (SELECT id, login FROM users WHERE id = $2), c AS (
		INSERT INTO cli_session (org_id, user_id, client_id, refresh_hash, expires_at, absolute_expires_at)
		SELECT $1, id, 'werbot-cli', sha256(gen_random_uuid()::text::bytea), now() + interval '1 hour', now() + interval '1 day' FROM u RETURNING id)
		SELECT c.id, u.login FROM c, u`, owner.org, owner.alice).Scan(&id, &login))
	return id, func(o *planeOrg, id string) (string, error) {
		res, err := o.gw.client.AuthenticateUser(t.Context(), connect.NewRequest(&gatewayv1.AuthenticateUserRequest{ClientIp: "127.0.0.1",
			By: &gatewayv1.AuthenticateUserRequest_Cert{Cert: &gatewayv1.CertIdentity{UserId: owner.alice, CliSessionId: id, Login: login}}}))
		return answerOf(res, err, func(m *gatewayv1.AuthenticateUserResponse) string {
			assert.Equal(t, owner.alice, m.GetUserId())
			return "found"
		})
	}
}}

// TestTunnelTenancyToolCall: a session of a run of A that names a tool call of B starts
// without a tool call, as with an id that does not exist, and nothing of B changes. A tool
// call of the run itself is stored.
func TestTunnelTenancyToolCall(t *testing.T) {
	s := startPlane(t)
	a, b := newPlaneOrg(t, s), newPlaneOrg(t, s)
	toolCall := func(o *planeOrg) string {
		return s.insert(t, "INSERT INTO agent_tool_call (org_id, run_id, tool, status) VALUES ($1, $2, 'ssh_exec', 'running')", o.org, o.run).String()
	}
	own, foreign := toolCall(a), toolCall(b)
	before := s.digest(t, b.org)
	for _, c := range []struct{ id, want string }{{foreign, "not linked"}, {uuid.NewString(), "not linked"}, {own, "linked"}} {
		got, err := a.startNaming(t, "tool_call_id", c.id, &gatewayv1.StartSessionRequest{Kind: "exec", Command: "ls", AgentRunId: a.run, ToolCallId: c.id})
		require.NoError(t, err)
		assert.Equal(t, c.want, got)
	}
	assert.Equal(t, before, s.digest(t, b.org), "nothing of B changed")
	got, err := b.startNaming(t, "tool_call_id", foreign, &gatewayv1.StartSessionRequest{Kind: "exec", Command: "ls", AgentRunId: b.run, ToolCallId: foreign})
	require.NoError(t, err)
	assert.Equal(t, "linked", got, "the gateway of B")
}

// TestTunnelTenancyHeartbeat: a heartbeat of A lists a lost session of B as active and has
// denials with a session, a user and an agent run of B. B stays as it is: its session stays lost and
// its journal gets nothing. In the journal of A the denial of the foreign session is left
// out, and those of the foreign user and the foreign run are events of nobody. With its own ids the lost
// session of A is open again, and its denials belong to it.
func TestTunnelTenancyHeartbeat(t *testing.T) {
	s := startPlane(t)
	a, b := newPlaneOrg(t, s), newPlaneOrg(t, s)
	lost, foreignLost := a.startSession(t, a.ssh, "terminal"), b.startSession(t, b.ssh, "terminal")
	s.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'gateway_lost', lost_at = now() WHERE id = ANY($1)", []string{lost, foreignLost})
	open, foreignOpen := a.startSession(t, a.ssh, "terminal"), b.startSession(t, b.ssh, "terminal")
	before := s.digest(t, b.org)

	st := a.gw.client.Connect(t.Context())
	require.NoError(t, st.Send(&gatewayv1.ConnectRequest{Msg: &gatewayv1.ConnectRequest_Heartbeat{Heartbeat: &gatewayv1.Heartbeat{
		Version: "test", ActiveSessionIds: []string{foreignLost, lost, open}, Denials: []*gatewayv1.Denial{
			{SessionId: foreignOpen, Resource: "srv", Kind: "terminal", Target: "ls", Reason: "denied"},
			{SessionId: open, Resource: "srv", Kind: "terminal", Target: "ls", Reason: "denied"},
			{UserId: b.alice, Resource: "srv", Kind: "terminal", Reason: "target_not_allowed"},
			{UserId: a.alice, Resource: "srv", Kind: "terminal", Reason: "target_not_allowed"},
			{AgentRunId: b.run, Resource: "srv", Kind: "exec", Target: "ls", Reason: "denied"},
			{AgentRunId: a.run, Resource: "srv", Kind: "exec", Target: "ls", Reason: "denied"},
		}}}}))
	const denials = "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'session.deny' AND data->>'agent_run_id' = $2"
	require.Eventually(t, func() bool { return a.count(t, denials, a.org, a.run) == 1 }, 10*time.Second, 20*time.Millisecond, "the last denial is stored")

	assert.Equal(t, before, s.digest(t, b.org), "nothing of B changed")
	assert.Equal(t, 1, a.count(t, "SELECT count(*) FROM session WHERE id = $1 AND ended_at IS NULL", lost), "its own lost session is open again")
	rows, err := s.sys.Query(t.Context(), "SELECT target_id FROM audit_event WHERE org_id = $1 AND action = 'session.command_denied'", a.org)
	require.NoError(t, err)
	denied, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Equal(t, []string{open}, denied, "the denial of its own session only")

	const users = "SELECT coalesce(actor_user_id::text, '') FROM audit_event WHERE org_id = $1 AND data->>'reason' = 'target_not_allowed' ORDER BY id"
	rows, err = s.sys.Query(t.Context(), users, a.org)
	require.NoError(t, err)
	actors, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	assert.Equal(t, []string{"", a.alice}, actors, "the foreign user is nobody")

	recs, _, err := session.New(s.pool).DecisionHistory(t.Context(), a.org, time.Now().Add(-time.Hour), time.Now().Add(time.Hour), 100)
	require.NoError(t, err)
	var runs []string
	for _, r := range recs {
		if r.Source == session.SourceSessionDeny {
			require.NotNil(t, r.RunID)
			runs = append(runs, r.RunID.String())
			assert.Equal(t, a.alice, r.UserID.String(), "the sponsor of its own run")
		}
	}
	assert.Equal(t, []string{a.run}, runs, "the foreign run is nobody's")
}
