package app

import (
	"context"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/agentic"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestOAuthAgentsConsent: the consent adapter names the agent of an MCP
// client by mcpserver.AgentName, one per sponsor and name; PreviewAgent
// reports an existing agent's limits; a frozen agent is refused
// (FailedPrecondition), a new one of a locked sponsor too (PermissionDenied),
// and other errors pass through.
func TestOAuthAgentsConsent(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	f := dbtest.Seed(t, pool)
	ctx := context.Background()
	a := oauthAgents{agents: agentic.New(pool, &dbtest.Mails{}, agentic.Config{}), logger: slog.New(slog.DiscardHandler)}

	name, limits, err := a.PreviewAgent(ctx, f.OrgID, f.MemberID, "[Claude Code]")
	require.NoError(t, err)
	assert.Equal(t, "claude-code-", name, "the name EnsureAgent will use")
	assert.EqualValues(t, 100, limits.GetMaxActions(), "defaults before the agent exists")

	id, err := a.EnsureAgent(ctx, f.OrgID, f.MemberID, "[Claude Code]")
	require.NoError(t, err)
	var stored string
	var sponsor uuid.UUID
	require.NoError(t, sys.QueryRow(ctx, "SELECT name, sponsor_user_id FROM agent WHERE id = $1", id).Scan(&stored, &sponsor))
	assert.Equal(t, "claude-code-", stored)
	assert.Equal(t, f.MemberID, sponsor)
	again, err := a.EnsureAgent(ctx, f.OrgID, f.MemberID, "[Claude Code]")
	require.NoError(t, err)
	assert.Equal(t, id, again, "one agent per sponsor and client name")
	other, err := a.EnsureAgent(ctx, f.OrgID, f.OwnerID, "[Claude Code]")
	require.NoError(t, err)
	assert.NotEqual(t, id, other, "another sponsor gets their own")

	_, err = sys.Exec(ctx, `UPDATE agent SET limits = '{"max_actions": 7, "max_concurrent": 2}' WHERE id = $1`, id)
	require.NoError(t, err)
	_, limits, err = a.PreviewAgent(ctx, f.OrgID, f.MemberID, "[Claude Code]")
	require.NoError(t, err)
	assert.EqualValues(t, 7, limits.GetMaxActions())
	assert.EqualValues(t, 2, limits.GetMaxConcurrent())

	_, err = sys.Exec(ctx, "UPDATE agent SET status = 'frozen' WHERE id = $1", id)
	require.NoError(t, err)
	frozen, err := a.EnsureAgent(ctx, f.OrgID, f.MemberID, "[Claude Code]")
	require.ErrorIs(t, err, apperr.ErrFailedPrecondition)
	assert.ErrorContains(t, err, "agent is frozen")
	assert.Equal(t, uuid.Nil, frozen)

	b := dbtest.Seed(t, pool)
	f.Lock(t, pool, "agents_of_user", &f.OwnerID)
	kept, err := a.EnsureAgent(ctx, f.OrgID, f.OwnerID, "[Claude Code]")
	require.NoError(t, err, "a lock leaves the consent to an existing agent")
	assert.Equal(t, other, kept)
	locked, err := a.EnsureAgent(ctx, f.OrgID, f.OwnerID, "Codex")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	require.ErrorContains(t, err, "agent is locked")
	assert.Equal(t, uuid.Nil, locked)
	assert.Equal(t, 2, countRows(t, sys, "SELECT count(*) FROM agent WHERE org_id = $1", f.OrgID), "no agent of a locked sponsor")
	_, err = a.EnsureAgent(ctx, b.OrgID, b.OwnerID, "Codex")
	require.NoError(t, err, "the lock of A is not the one of B")

	_, err = a.EnsureAgent(ctx, f.OrgID, uuid.New(), "x")
	require.ErrorIs(t, err, apperr.ErrNotFound, "a sponsor outside the organization: agentic's error")
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, _, err = a.PreviewAgent(cancelled, f.OrgID, f.MemberID, "x")
	require.ErrorIs(t, err, context.Canceled)
}
