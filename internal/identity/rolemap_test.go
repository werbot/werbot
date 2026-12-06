package identity

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestApplyRoleMapping: role rules over the groups set admin or member;
// team rules, owners and mappings without role rules change nothing.
func TestApplyRoleMapping(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "acme")
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	olga := seedUser(t, pool, org, "olga", principal.RoleOwner)
	team := seedTeam(t, pool, org, "ops")
	ref := IdPRef{OrgID: org, IdPID: uuid.New(), Mapping: []ClaimMapping{
		{Claim: "groups", Regex: "ops-admins", Role: principal.RoleAdmin},
		{Claim: "groups", Regex: ".*", TeamID: &team},
	}}
	apply := func(ref IdPRef, user uuid.UUID, groups ...string) {
		t.Helper()
		require.NoError(t, dbx.InOrg(context.Background(), pool, org, uuid.Nil, func(tx pgx.Tx) error {
			return svc.ApplyRoleMapping(context.Background(), tx, ref, user, groups)
		}))
	}
	audits := func(user uuid.UUID) []map[string]any {
		t.Helper()
		rows, err := pool.Query(context.Background(), `SELECT data FROM audit_event WHERE action = 'member.role_update'
			AND actor_kind = 'system' AND actor_user_id IS NULL AND target_type = 'user' AND target_id = $1 ORDER BY id`, user.String())
		require.NoError(t, err)
		out, err := pgx.CollectRows(rows, pgx.RowTo[map[string]any])
		require.NoError(t, err)
		return out
	}
	idp := ref.IdPID.String()

	apply(ref, bob, "ops-admins")
	assert.Equal(t, principal.RoleAdmin, roleOf(t, pool, org, bob))
	apply(ref, bob, "ops-admins")
	apply(ref, bob)
	assert.Equal(t, principal.RoleMember, roleOf(t, pool, org, bob), "no match: member")
	assert.Equal(t, []map[string]any{{"from": "member", "to": "admin", "idp_id": idp},
		{"from": "admin", "to": "member", "idp_id": idp}}, audits(bob), "an unchanged role is not audited")
	assert.Zero(t, countRows(t, pool, "SELECT count(*) FROM team_member"), "team rules are ignored")

	apply(ref, olga)
	apply(ref, olga, "ops-admins")
	assert.Equal(t, principal.RoleOwner, roleOf(t, pool, org, olga), "an owner keeps the role")
	assert.Empty(t, audits(olga))

	owner := IdPRef{OrgID: org, IdPID: ref.IdPID, Mapping: []ClaimMapping{{Claim: "groups", Regex: "x", Role: principal.RoleOwner}}}
	apply(owner, bob, "x")
	assert.Equal(t, principal.RoleMember, roleOf(t, pool, org, bob), "a rule never grants owner")

	apply(ref, bob, "ops-admins")
	require.Equal(t, principal.RoleAdmin, roleOf(t, pool, org, bob))
	apply(IdPRef{OrgID: org, IdPID: ref.IdPID, Mapping: ref.Mapping[1:]}, bob)
	assert.Equal(t, principal.RoleAdmin, roleOf(t, pool, org, bob), "no role rules: the role stays")
}
