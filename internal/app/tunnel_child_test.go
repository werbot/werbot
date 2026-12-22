package app

import (
	"context"
	"net/netip"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/internal/tunnel"
)

// Through the tunnel adapters a child links to its parent; the child of an
// agent's session counts an action of the parent's run, and a refused one
// leaves no session.
func TestTunnelStartChild(t *testing.T) {
	s := newAgentStage(t)
	ctx := context.Background()
	child := func(parent uuid.UUID) (uuid.UUID, error) {
		st := tunnel.SessionStart{OrgID: s.f.OrgID, GatewayID: s.f.GatewayID, InstanceID: s.f.InstanceID, UserID: s.f.MemberID,
			ResourceID: s.f.ResourceID, ClientIP: netip.MustParseAddr("10.0.0.1"), Kind: "exec", Command: "ls", ParentID: &parent}
		var err error
		if st.AgentRunID, err = s.d.Sessions.ParentRun(ctx, st.OrgID, st.InstanceID, st.UserID, st.ResourceID, parent); err != nil {
			return uuid.Nil, err
		}
		return s.d.Sessions.Start(ctx, st)
	}

	person, err := s.startExec(s.f.MemberID, nil)
	require.NoError(t, err)
	id, err := child(person)
	require.NoError(t, err)
	var parent uuid.UUID
	require.NoError(t, s.pool.QueryRow(ctx, "SELECT parent_id FROM session WHERE id = $1", id).Scan(&parent))
	assert.Equal(t, person, parent)

	_, run := s.run(t, s.f.MemberID, "a1", 2)
	agent, err := s.startExec(s.f.MemberID, &run)
	require.NoError(t, err)
	_, err = child(agent)
	require.NoError(t, err)
	assert.Equal(t, 2, s.sessionsOf(t, run))
	_, err = child(agent)
	assertFailedPrecondition(t, err, "agent limit exceeded")
	assert.Equal(t, 2, s.sessionsOf(t, run), "no session past the limit")
	s.exec(t, "UPDATE agent_run SET max_actions = 10 WHERE id = $1", run)

	require.NoError(t, s.d.Sessions.End(ctx, s.f.OrgID, s.f.InstanceID, agent, "closed", nil, nil))
	_, err = child(agent)
	require.ErrorIs(t, err, session.ErrParentNotFound)
	_, err = s.d.Sessions.Start(ctx, tunnel.SessionStart{OrgID: s.f.OrgID, GatewayID: s.f.GatewayID, InstanceID: s.f.InstanceID,
		UserID: s.f.MemberID, ResourceID: s.f.ResourceID, ClientIP: netip.MustParseAddr("10.0.0.1"), Kind: "exec", AgentRunID: &run, ParentID: &agent})
	require.ErrorIs(t, err, session.ErrParentNotFound, "a parent that ended after ParentRun")
}
