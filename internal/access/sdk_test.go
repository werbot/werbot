package access_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/internal/tenancy"
	"github.com/werbot/werbot/sdk"
)

// inOrg runs fn in a transaction of org, as a module would.
func inOrg(pool *pgxpool.Pool, org uuid.UUID, fn func(tx pgx.Tx) error) error {
	return dbx.InOrg(bg, pool, org, uuid.Nil, fn)
}

// orgOf is bg in the organization of f, as Host.WithOrg makes it for a
// module call without a principal: Get, Decide and RevokeGrants read in it.
func orgOf(f dbtest.Fixture) context.Context { return tenancy.WithOrg(bg, f.OrgID) }

// disable disables the membership of user in org.
func disable(t *testing.T, pool *pgxpool.Pool, org, user uuid.UUID) {
	t.Helper()
	_, err := pool.Exec(bg, "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE org_id = $1 AND user_id = $2", org, user)
	require.NoError(t, err)
}

func TestApprovalsDecide(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	ap := svc.Approvals()
	a := pending(t, svc, f, f.MemberID)

	for _, via := range []string{sdk.ViaUI, sdk.ViaOnCall, "Bad", ""} {
		assert.ErrorIs(t, ap.Decide(orgOf(f), a.ID, f.AdminID, sdk.VoteApprove, "", via), sdk.ErrInvalidArgument, "via %q", via)
	}
	assert.ErrorIs(t, ap.Decide(orgOf(f), a.ID, f.AdminID, "maybe", "", "slack"), sdk.ErrInvalidArgument)
	assert.ErrorIs(t, ap.Decide(orgOf(f), uuid.New(), f.AdminID, sdk.VoteApprove, "", "slack"), sdk.ErrNotFound)

	admin2 := dbtest.User(t, pool, f.OrgID, principal.RoleAdmin)
	disable(t, pool, f.OrgID, admin2)
	other := dbtest.Seed(t, pool)
	for name, user := range map[string]uuid.UUID{"no right": f.OtherMemberID, "disabled": admin2, "other org": other.OwnerID,
		"requester": f.MemberID} {
		err := ap.Decide(orgOf(f), a.ID, user, sdk.VoteApprove, "", "slack")
		assert.ErrorIs(t, err, sdk.ErrNotEligible, name)
	}
	assert.Empty(t, votes(t, pool, a.ID))

	require.NoError(t, ap.Decide(orgOf(f), a.ID, f.AdminID, sdk.VoteApprove, "ok", "slack"))
	assert.Equal(t, access.StatusApproved, status(t, pool, a.ID))
	assert.Equal(t, []voteRow{{f.AdminID, 0, sdk.VoteApprove, "slack", "ok"}}, votes(t, pool, a.ID))
	assert.NotEmpty(t, grants(t, pool, a.ID))
	err := ap.Decide(orgOf(f), a.ID, f.OwnerID, sdk.VoteDeny, "", "slack")
	require.ErrorIs(t, err, sdk.ErrNotPending)
	assert.ErrorContains(t, err, "request is not pending", "the core text is kept")
}

func TestApprovalsDecideVotesOnce(t *testing.T) {
	e := newRuleEnv(t)
	a := e.pending(t)
	ap := e.svc.Approvals()
	require.NoError(t, ap.Decide(orgOf(e.f), a.ID, e.f.AdminID, sdk.VoteApprove, "", "slack"))
	err := ap.Decide(orgOf(e.f), a.ID, e.f.AdminID, sdk.VoteApprove, "", "slack")
	require.ErrorIs(t, err, sdk.ErrNotEligible)
	assert.ErrorContains(t, err, "you have already voted on this request")
	e.stepPast(t, a.ID, 0)
	err = ap.Decide(orgOf(e.f), a.ID, e.f.OwnerID, sdk.VoteApprove, "", "slack")
	require.ErrorIs(t, err, sdk.ErrNotPending)
	assert.ErrorContains(t, err, "request expired")
}

func TestApprovalsGet(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	pol := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	a := pending(t, svc, f, f.MemberID)
	got, err := svc.Approvals().Get(orgOf(f), a.ID)
	require.NoError(t, err)
	assert.Equal(t, sdk.Approval{ID: a.ID, OrgID: f.OrgID, RequesterUserID: f.MemberID, PolicyID: &pol, ResourceID: &f.ResourceID,
		Kind: "access", Status: sdk.ApprovalPending, CreatedAt: a.CreatedAt, ExpiresAt: a.ExpiresAt,
		Reason: "x", Title: loginOf(t, pool, f.MemberID) + " requests access to web", URL: "https://werbot.test/activity/requests?id=" + a.ID.String(),
		PolicyIDs: []uuid.UUID{pol}}, got)
	_, err = svc.Approvals().Get(orgOf(f), uuid.New())
	assert.ErrorIs(t, err, sdk.ErrNotFound)
}
