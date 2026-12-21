package session

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// usage lists the usage_daily rows of org as "kind:subject".
func (e env) usage(t *testing.T, org uuid.UUID) []string {
	t.Helper()
	rows, err := e.sys.Query(bg, "SELECT kind || ':' || subject_id::text FROM usage_daily WHERE org_id = $1 ORDER BY 1", org)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}

func (e env) startAs(user uuid.UUID, guard func(context.Context, pgx.Tx) error) error {
	_, err := e.svc.Start(bg, Start{OrgID: e.org, UserID: user, ResourceID: e.res, GatewayID: e.gw, InstanceID: e.a,
		ClientIP: netip.MustParseAddr("10.0.0.1"), Guard: guard})
	return err
}

func TestSessionStartCountsPerson(t *testing.T) {
	e := setup(t)
	other := dbtest.Org(t, e.pool)
	require.NoError(t, e.startAs(e.user, nil))
	assert.Equal(t, []string{"human:" + e.user.String()}, e.usage(t, e.org))
	assert.Empty(t, e.usage(t, other))
}

// The session of a run shows its agent to be active, never the sponsor, whom
// the audit row still names.
func TestSessionStartCountsAgent(t *testing.T) {
	e := setup(t)
	other := dbtest.Org(t, e.pool)
	agent := dbtest.Agent(t, e.pool, e.org, e.user, "a1")
	run := dbtest.AgentRun(t, e.pool, e.org, agent, 10, 4)
	_, err := e.startAgent(&run, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, []string{"agent:" + agent.String()}, e.usage(t, e.org))
	assert.Empty(t, e.usage(t, other))

	var actor uuid.UUID
	var kind string
	require.NoError(t, e.sys.QueryRow(bg, "SELECT actor_user_id, actor_kind FROM audit_event WHERE action = 'session.start'").
		Scan(&actor, &kind))
	assert.Equal(t, e.user, actor)
	assert.Equal(t, "user", kind)

	// A run that is not found counts nobody: the sponsor never stands in.
	require.NoError(t, dbx.InOrg(bg, e.pool, e.org, e.user, func(tx pgx.Tx) error {
		return recordStart(bg, tx, Start{OrgID: e.org, UserID: e.user, AgentRunID: new(uuid.New())}, nil)
	}))
	assert.Equal(t, []string{"agent:" + agent.String()}, e.usage(t, e.org))
}

// Refused attempts of the gateway and the ends of sessions show nobody to be active.
func TestGatewayEventsNotCounted(t *testing.T) {
	e := setup(t)
	require.NoError(t, e.startAs(e.user, nil))
	counted := []string{"human:" + e.user.String()}
	require.Equal(t, counted, e.usage(t, e.org), "control: a start counts")

	idle := e
	idle.user = dbtest.User(t, e.pool, e.org, "member")
	run := idle.agentRun(t, "a1")
	ofRun := func(id uuid.UUID) uuid.UUID {
		idle.exec(t, "UPDATE session SET agent_run_id = $2 WHERE id = $1", id, run)
		return id
	}
	require.NoError(t, e.svc.Deny(bg, e.org, []Denial{{UserID: &idle.user, Resource: "web", Kind: "exec", Reason: "denied"}}))
	require.NoError(t, e.svc.End(bg, e.org, e.a, ofRun(idle.open(t, &e.a, time.Hour)), "closed", nil, nil))
	ofRun(idle.open(t, &e.a, time.Hour))
	n, err := e.svc.EndMissing(bg, e.org, e.a, nil, "missing")
	require.NoError(t, err)
	require.EqualValues(t, 1, n)
	ofRun(idle.open(t, nil, time.Hour))
	n, err = e.svc.EndLost(bg, time.Hour)
	require.NoError(t, err)
	require.EqualValues(t, 1, n)

	require.Equal(t, 2, e.endAudits(t, "gateway"))
	require.Equal(t, 1, e.endAudits(t, "system"))
	assert.Equal(t, counted, e.usage(t, e.org))
}

// A start that is rolled back leaves no usage row.
func TestSessionStartRollbackNotCounted(t *testing.T) {
	e := setup(t)
	require.NoError(t, e.startAs(e.user, nil))
	second := dbtest.User(t, e.pool, e.org, "member")
	refused := errors.New("refused")
	require.ErrorIs(t, e.startAs(second, func(context.Context, pgx.Tx) error { return refused }), refused)
	assert.Equal(t, []string{"human:" + e.user.String()}, e.usage(t, e.org))
}
