package agentic_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// TestFreezeAgentTx: the sponsor's active agent freezes in the caller's tx,
// audited agent.update {status frozen, reason} by the actor (user) or the
// system, and its profiles are revoked (agent_frozen) in the same tx; a
// frozen agent is nil with no event; another sponsor's, another
// organization's and an unknown agent are ErrNotFound and the tx stays usable.
func TestFreezeAgentTx(t *testing.T) {
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	sys := dbtest.SystemPool(t, pool)
	profiles := &fakeProfiles{}
	svc := agentic.New(pool, &dbtest.Mails{}, agentic.Config{RevokeProfiles: profiles.RevokeAgentProfiles})
	mine, sysAgent := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "claude"), dbtest.Agent(t, pool, f.OrgID, f.MemberID, "codex")
	b := dbtest.Seed(t, pool)
	foreign := dbtest.Agent(t, pool, b.OrgID, b.MemberID, "claude")
	inTx := func(fn func(tx pgx.Tx) error) error { return dbx.InOrg(t.Context(), pool, f.OrgID, uuid.Nil, fn) }
	freeze := func(tx pgx.Tx, sponsor, agent uuid.UUID, actor *uuid.UUID, reason string) error {
		return svc.FreezeAgentTx(t.Context(), tx, f.OrgID, sponsor, agent, actor, reason)
	}

	require.NoError(t, inTx(func(tx pgx.Tx) error {
		require.ErrorIs(t, freeze(tx, f.OtherMemberID, mine, &f.AdminID, "r"), apperr.ErrNotFound, "another sponsor's")
		require.ErrorIs(t, freeze(tx, b.MemberID, foreign, &f.AdminID, "r"), apperr.ErrNotFound, "another org's")
		require.ErrorIs(t, freeze(tx, f.MemberID, uuid.New(), &f.AdminID, "r"), apperr.ErrNotFound, "unknown")
		return freeze(tx, f.MemberID, mine, &f.AdminID, "access_review:1")
	}), "the refusals keep the tx usable")
	assert.True(t, profiles.inTx, "profiles revoked inside the freezing tx")
	assert.Equal(t, f.AdminID, profiles.actor)
	require.NoError(t, inTx(func(tx pgx.Tx) error { return freeze(tx, f.MemberID, sysAgent, nil, "access_review:1:overdue") }))
	assert.Equal(t, uuid.Nil, profiles.actor, "the system revokes the profiles")
	require.NoError(t, inTx(func(tx pgx.Tx) error { return freeze(tx, f.MemberID, mine, nil, "again") }), "frozen: nil")

	assert.Equal(t, []string{mine.String() + " agent_frozen", sysAgent.String() + " agent_frozen"}, profiles.calls)
	for id, want := range map[uuid.UUID]string{mine: "frozen", sysAgent: "frozen", foreign: "active"} {
		var status string
		require.NoError(t, sys.QueryRow(t.Context(), "SELECT status FROM agent WHERE id = $1", id).Scan(&status))
		assert.Equal(t, want, status)
	}
	got := events(t, sys, "agent.update")
	require.Len(t, got, 2, "no event for the frozen agent")
	assert.Equal(t, event{Actor: &f.AdminID, ActorKind: "user", TargetID: mine.String(),
		Data: map[string]any{"limits": map[string]any{}, "status": "frozen", "reason": "access_review:1"}}, got[0])
	assert.Equal(t, event{ActorKind: "system", TargetID: sysAgent.String(),
		Data: map[string]any{"limits": map[string]any{}, "status": "frozen", "reason": "access_review:1:overdue"}}, got[1])

	profiles.err = assert.AnError
	third := dbtest.Agent(t, pool, f.OrgID, f.MemberID, "gemini")
	require.Error(t, inTx(func(tx pgx.Tx) error { return freeze(tx, f.MemberID, third, nil, "r") }))
	var status string
	require.NoError(t, sys.QueryRow(t.Context(), "SELECT status FROM agent WHERE id = $1", third).Scan(&status))
	assert.Equal(t, "active", status, "a failed profile revoke rolls the freeze back")
}
