package identity

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
)

func TestTeamLifecycle(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")

	team, err := svc.CreateTeam(ctx, "ops")
	require.NoError(t, err)
	assert.Equal(t, "ops", team.Name)
	_, err = svc.CreateTeam(ctx, "ops")
	assert.ErrorIs(t, err, apperr.ErrAlreadyExists)
	_, err = svc.CreateTeam(ctx, " ")
	assert.ErrorIs(t, err, apperr.ErrInvalidArgument)

	renamed, err := svc.RenameTeam(ctx, team.ID, "sre")
	require.NoError(t, err)
	assert.Equal(t, "sre", renamed.Name)

	require.NoError(t, svc.AddTeamMember(ctx, team.ID, bob))
	assert.ErrorIs(t, svc.AddTeamMember(ctx, team.ID, bob), apperr.ErrAlreadyExists)
	teams, err := svc.ListTeams(ctx)
	require.NoError(t, err)
	require.Len(t, teams, 1)
	assert.Equal(t, []uuid.UUID{bob}, teams[0].MemberUserIDs)

	ids, err := svc.UserTeams(context.Background(), org, bob)
	require.NoError(t, err)
	assert.Equal(t, []uuid.UUID{team.ID}, ids)

	require.NoError(t, svc.RemoveTeamMember(ctx, team.ID, bob))
	assert.ErrorIs(t, svc.RemoveTeamMember(ctx, team.ID, bob), apperr.ErrNotFound)
	ids, err = svc.UserTeams(context.Background(), org, bob)
	require.NoError(t, err)
	assert.Empty(t, ids)

	require.NoError(t, svc.DeleteTeam(ctx, team.ID))
	assert.ErrorIs(t, svc.DeleteTeam(ctx, team.ID), apperr.ErrNotFound)
	teams, err = svc.ListTeams(ctx)
	require.NoError(t, err)
	assert.Empty(t, teams)

	assert.Equal(t, []string{"team.create", "team.rename", "team.member_add", "team.member_remove", "team.delete"}, dbtest.AuditActions(t, pool)[1:]) // [0] is auth.login
}

func TestMemberCannotManageTeams(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "bob")

	_, err := svc.ListTeams(ctx)
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)
	_, err = svc.CreateTeam(ctx, "ops")
	assert.ErrorIs(t, err, apperr.ErrPermissionDenied)
}

func TestCrossOrgIsolationTeams(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org1, org2 := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Beta")
	alice := seedUser(t, pool, org1, "alice", principal.RoleOwner)
	zed := seedUser(t, pool, org2, "zed", principal.RoleOwner)
	ctx1, _ := loginCtx(t, svc, "alice")
	ctx2, _ := loginCtx(t, svc, "zed")

	other, err := svc.CreateTeam(ctx2, "ops")
	require.NoError(t, err)
	mine, err := svc.CreateTeam(ctx1, "ops")
	require.NoError(t, err)

	_, err = svc.RenameTeam(ctx1, other.ID, "x")
	assert.ErrorIs(t, err, apperr.ErrNotFound)
	assert.ErrorIs(t, svc.DeleteTeam(ctx1, other.ID), apperr.ErrNotFound)
	assert.ErrorIs(t, svc.AddTeamMember(ctx1, other.ID, alice), apperr.ErrNotFound)
	assert.ErrorIs(t, svc.AddTeamMember(ctx1, mine.ID, zed), apperr.ErrNotFound)
	assert.ErrorIs(t, svc.RemoveTeamMember(ctx1, other.ID, zed), apperr.ErrNotFound)

	teams, err := svc.ListTeams(ctx1)
	require.NoError(t, err)
	require.Len(t, teams, 1)
	assert.Equal(t, mine.ID, teams[0].ID)
}

func TestRemovedMemberLeavesTeams(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org := seedOrg(t, pool, "Acme")
	seedUser(t, pool, org, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	ctx, _ := loginCtx(t, svc, "alice")

	team, err := svc.CreateTeam(ctx, "ops")
	require.NoError(t, err)
	require.NoError(t, svc.AddTeamMember(ctx, team.ID, bob))
	require.NoError(t, svc.RemoveMember(ctx, bob))

	ids, err := svc.UserTeams(context.Background(), org, bob)
	require.NoError(t, err)
	assert.Empty(t, ids)
	teams, err := svc.ListTeams(ctx)
	require.NoError(t, err)
	require.Len(t, teams, 1)
	assert.Empty(t, teams[0].MemberUserIDs)
}

func TestOrgMembers(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org, other := seedOrg(t, pool, "Acme"), seedOrg(t, pool, "Beta")
	alice := seedUser(t, pool, org, "alice", principal.RoleOwner)
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	seedUser(t, pool, other, "zed", principal.RoleOwner)
	ctx, _ := loginCtx(t, svc, "alice")
	ops, err := svc.CreateTeam(ctx, "ops")
	require.NoError(t, err)
	dev, err := svc.CreateTeam(ctx, "dev")
	require.NoError(t, err)
	for _, team := range []uuid.UUID{ops.ID, dev.ID} {
		require.NoError(t, svc.AddTeamMember(ctx, team, bob))
	}

	got, err := svc.OrgMembers(context.Background(), org)
	require.NoError(t, err)
	want := []OrgMember{{UserID: alice, TeamIDs: []uuid.UUID{}}, {UserID: bob, TeamIDs: sortedIDs(ops.ID, dev.ID)}}
	byID := func(a, b OrgMember) int { return strings.Compare(a.UserID.String(), b.UserID.String()) }
	slices.SortFunc(want, byID)
	assert.Equal(t, want, got, "members of org only, by user id, teams sorted")

	support, request := dbtest.NewSupport(t, pool, dbtest.Tenant{ID: org, Name: "Acme"})
	dbtest.GrantSupport(t, pool, request)
	want = append(want, OrgMember{UserID: support, TeamIDs: []uuid.UUID{}, Support: true})
	slices.SortFunc(want, byID)
	got, err = svc.OrgMembers(context.Background(), org)
	require.NoError(t, err)
	assert.Equal(t, want, got, "support is marked")
	_, err = pool.Exec(context.Background(), `WITH r AS (UPDATE support_access_request SET role = 'member' WHERE id = $1)
		UPDATE membership SET role = 'member' WHERE support_request_id = $1`, request)
	require.NoError(t, err)
	got, err = svc.OrgMembers(context.Background(), org)
	require.NoError(t, err)
	assert.Equal(t, want, got, "whatever its role")
	_, err = pool.Exec(context.Background(), "UPDATE membership SET created_at = now() - interval '1 hour', expires_at = now() - interval '1 second' WHERE user_id = $1", support)
	require.NoError(t, err)
	got, err = svc.OrgMembers(context.Background(), org)
	require.NoError(t, err)
	assert.Equal(t, want, got, "also when the access has expired")
}

func sortedIDs(ids ...uuid.UUID) []uuid.UUID {
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
	return ids
}

// orgChanged listens on werbot_org_changed; the func returns the payload of
// the next notification, "" after a second without one.
func orgChanged(t *testing.T, pool *pgxpool.Pool) func() string {
	t.Helper()
	conn, err := pool.Acquire(context.Background())
	require.NoError(t, err)
	t.Cleanup(conn.Release)
	_, err = conn.Exec(context.Background(), "LISTEN werbot_org_changed")
	require.NoError(t, err)
	return func() string {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		n, err := conn.Conn().WaitForNotification(ctx)
		if err != nil {
			return ""
		}
		return n.Payload
	}
}

// TestTeamTx: the team functions of modules in the module's transaction.
// The idempotent calls keep the transaction usable; every change notifies.
func TestTeamTx(t *testing.T) {
	svc, pool, _ := newTestService(t)
	org, other := seedOrg(t, pool, "acme"), seedOrg(t, pool, "other")
	bob := seedUser(t, pool, org, "bob", principal.RoleMember)
	sam := seedUser(t, pool, other, "sam", principal.RoleMember)
	foreign := seedTeam(t, pool, other, "theirs", sam)
	ctx := context.Background()
	next := orgChanged(t, pool)
	inTx := func(fn func(tx pgx.Tx) error) error { return dbx.InOrg(ctx, pool, org, uuid.Nil, fn) }
	set := func(team, user uuid.UUID, member bool) error {
		return inTx(func(tx pgx.Tx) error { return svc.SetTeamMemberTx(ctx, tx, org, team, user, member) })
	}

	var team uuid.UUID
	require.NoError(t, inTx(func(tx pgx.Tx) (err error) { team, err = svc.CreateTeamTx(ctx, tx, org, " ops "); return err }))
	assert.Equal(t, org.String(), next(), "create")
	for name, want := range map[string]error{"ops": apperr.ErrAlreadyExists, strings.Repeat("x", 65): apperr.ErrInvalidArgument, " ": apperr.ErrInvalidArgument} {
		require.ErrorIs(t, inTx(func(tx pgx.Tx) error { _, err := svc.CreateTeamTx(ctx, tx, org, name); return err }), want, name)
	}
	require.NoError(t, inTx(func(tx pgx.Tx) error { return svc.RenameTeamTx(ctx, tx, org, team, "dev") }))
	assert.Equal(t, org.String(), next(), "rename")
	require.ErrorIs(t, inTx(func(tx pgx.Tx) error { return svc.RenameTeamTx(ctx, tx, org, foreign, "x") }), apperr.ErrNotFound)

	require.NoError(t, inTx(func(tx pgx.Tx) error {
		for _, member := range []bool{true, true, false, false, true} {
			if err := svc.SetTeamMemberTx(ctx, tx, org, team, bob, member); err != nil {
				return err
			}
		}
		_, err := tx.Exec(ctx, "SELECT 1")
		return err
	}), "the transaction stays usable")
	assert.Equal(t, org.String(), next(), "membership")
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM team_member WHERE team_id = $1 AND user_id = $2", team, bob))
	require.ErrorIs(t, set(team, sam, true), apperr.ErrNotFound, "a user of another organization")
	require.ErrorIs(t, set(team, sam, false), apperr.ErrNotFound)
	require.ErrorIs(t, set(foreign, bob, true), apperr.ErrNotFound, "a team of another organization")
	require.ErrorIs(t, set(foreign, sam, false), apperr.ErrNotFound)
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM team_member WHERE team_id = $1", foreign))

	require.NoError(t, inTx(func(tx pgx.Tx) error { return svc.DeleteTeamTx(ctx, tx, org, team) }))
	assert.Equal(t, org.String(), next(), "delete")
	assert.Zero(t, countRows(t, pool, "SELECT count(*) FROM team_member WHERE org_id = $1", org))
	require.ErrorIs(t, inTx(func(tx pgx.Tx) error { return svc.DeleteTeamTx(ctx, tx, org, foreign) }), apperr.ErrNotFound)
	assert.Equal(t, 1, countRows(t, pool, "SELECT count(*) FROM team WHERE id = $1", foreign))
	assert.Empty(t, next(), "refusals notify nothing")
}
