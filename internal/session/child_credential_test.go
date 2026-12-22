package session

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// RefreshCredential finds its session through OpenSession: a child has no
// credential to renew, its parent has.
func TestOpenSessionRefusesChild(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	child, err := e.svc.Start(t.Context(), childOf(parent, p))
	require.NoError(t, err)

	got, err := e.svc.OpenSession(t.Context(), p.OrgID, p.InstanceID, parent)
	require.NoError(t, err, "positive control: the parent")
	assert.Equal(t, p.ResourceID, got.ResourceID)
	_, err = e.svc.OpenSession(t.Context(), p.OrgID, p.InstanceID, child)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}

// GetWriteCredential finds its session through OpenAgentSession: a write under
// an approval is the parent's, never a child's.
func TestOpenAgentSessionRefusesChild(t *testing.T) {
	e := newAppEnv(t)
	parent, p := e.parent(t)
	run := dbtest.AgentRun(t, e.pool, e.f.OrgID, dbtest.Agent(t, e.pool, e.f.OrgID, p.UserID, "a1"), 10, 4)
	e.exec(t, "UPDATE session SET agent_run_id = $2 WHERE id = $1", parent, run)
	child, err := e.svc.Start(t.Context(), childOf(parent, p))
	require.NoError(t, err)
	require.Equal(t, 1, e.count(t, "SELECT count(*) FROM session WHERE id = $1 AND agent_run_id = $2", child, run), "the child has the run")

	got, _, err := e.svc.OpenAgentSession(t.Context(), p.OrgID, p.InstanceID, parent)
	require.NoError(t, err, "positive control: the parent")
	assert.Equal(t, run, got)
	_, _, err = e.svc.OpenAgentSession(t.Context(), p.OrgID, p.InstanceID, child)
	require.ErrorIs(t, err, apperr.ErrNotFound)
}
