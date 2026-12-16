package identity

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestRemoveTeamMemberTx: the member leaves the team in the caller's tx,
// audited team.member_remove with the reason by the actor (user) or the
// system; a non-member, another organization's team and a repeat are
// ErrNotFound with no audit, and the tx stays usable.
func TestRemoveTeamMemberTx(t *testing.T) {
	svc, pool, _ := newTestService(t)
	ctx := t.Context()
	org, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Other")
	admin := seedUser(t, pool, org, "admin", principal.RoleAdmin)
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	carol := seedUser(t, pool, org, "carol", principal.RoleMember)
	ops, dev := dbtest.Team(t, pool, org, bob, carol), dbtest.Team(t, pool, org)
	foreign := dbtest.Team(t, pool, other)
	inTx := func(fn func(tx pgx.Tx) error) error { return dbx.InOrg(ctx, pool, org, uuid.Nil, fn) }

	require.NoError(t, inTx(func(tx pgx.Tx) error {
		require.ErrorIs(t, svc.RemoveTeamMemberTx(ctx, tx, org, dev, bob, &admin, "r"), apperr.ErrNotFound, "not a member")
		require.ErrorIs(t, svc.RemoveTeamMemberTx(ctx, tx, org, foreign, bob, &admin, "r"), apperr.ErrNotFound, "another org's team")
		return svc.RemoveTeamMemberTx(ctx, tx, org, ops, bob, &admin, "access_review:1")
	}), "the refusals keep the tx usable")
	require.NoError(t, inTx(func(tx pgx.Tx) error {
		return svc.RemoveTeamMemberTx(ctx, tx, org, ops, carol, nil, "access_review:1:overdue")
	}))
	err := inTx(func(tx pgx.Tx) error { return svc.RemoveTeamMemberTx(ctx, tx, org, ops, bob, nil, "r") })
	assert.ErrorIs(t, err, apperr.ErrNotFound, "a repeat")

	var members int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM team_member WHERE team_id = $1", ops).Scan(&members))
	assert.Zero(t, members)
	type event struct {
		Actor *uuid.UUID
		Kind  string
		Data  map[string]any
	}
	rows, err := pool.Query(context.Background(),
		"SELECT actor_user_id, actor_kind, data FROM audit_event WHERE action = 'team.member_remove' AND target_id = $1 ORDER BY id", ops.String())
	require.NoError(t, err)
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (event, error) {
		var e event
		var raw []byte
		if err := r.Scan(&e.Actor, &e.Kind, &raw); err != nil {
			return e, err
		}
		return e, json.Unmarshal(raw, &e.Data)
	})
	require.NoError(t, err)
	assert.Equal(t, []event{
		{Actor: &admin, Kind: "user", Data: map[string]any{"team_id": ops.String(), "user_id": bob.String(), "reason": "access_review:1"}},
		{Kind: "system", Data: map[string]any{"team_id": ops.String(), "user_id": carol.String(), "reason": "access_review:1:overdue"}},
	}, got)
}
