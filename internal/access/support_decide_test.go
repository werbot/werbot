package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestSupportSelectorNeedsPerson: a request by labels waits for a person too.
func TestSupportSelectorNeedsPerson(t *testing.T) {
	for _, set := range []string{"mode = 'auto'", "auto_condition = 'true'"} {
		t.Run(set, func(t *testing.T) {
			e := newSupportEnv(t)
			_, err := e.pool.Exec(bg, "INSERT INTO resource_label (org_id, resource_id, key, value) VALUES ($1, $2, 'case', '1')", e.f.OrgID, e.f.ResourceID)
			require.NoError(t, err)
			setPolicy(t, e.pool, e.policy, set)
			in := access.CreateRequestInput{Selector: map[string]string{"case": "1"}, Reason: "x"}
			a, err := e.svc.CreateRequest(bg, e.f.Principal(e.f.MemberID), in)
			require.NoError(t, err)
			require.Equal(t, access.StatusApproved, a.Status, "a regular member")
			a, err = e.svc.CreateRequest(bg, e.as(e.support), in)
			require.NoError(t, err)
			assert.Equal(t, access.StatusPending, a.Status)
			assert.Empty(t, grants(t, e.pool, a.ID))
			_, err = e.svc.Decide(bg, e.as(e.f.OwnerID), a.ID, true, "")
			require.NoError(t, err)
			assert.Len(t, grants(t, e.pool, a.ID), 1)
		})
	}
}

// TestSupportAsMember: support in the role member is support, not a regular member.
func TestSupportAsMember(t *testing.T) {
	e := newSupportEnv(t)
	_, err := e.pool.Exec(bg, `WITH r AS (UPDATE support_access_request SET role = 'member' WHERE requested_by = $1)
		UPDATE membership SET role = 'member' WHERE user_id = $1`, e.support)
	require.NoError(t, err)
	setPolicy(t, e.pool, e.policy, "mode = 'auto', break_glass = true")
	member, support := e.f.Principal(e.f.MemberID), e.f.Principal(e.support)
	require.Equal(t, principal.RoleMember, support.Role)
	a, err := e.ask(member, false)
	require.NoError(t, err)
	require.Equal(t, access.StatusApproved, a.Status, "a regular member")
	a, err = e.ask(support, false)
	require.NoError(t, err)
	assert.Equal(t, access.StatusPending, a.Status)
	require.ErrorIs(t, e.addVote(a.ID, sdk.Vote{UserID: e.f.OwnerID, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall}), sdk.ErrNotEligible)
	_, err = e.ask(member, true)
	require.NoError(t, err)
	e.refused(t, "support access cannot use break-glass", func() error { _, err := e.ask(support, true); return err })
}

// TestSupportSystemVoteKinds: the vote of a module is refused on a plan of support too, and
// whatever source it names.
func TestSupportSystemVoteKinds(t *testing.T) {
	e := newSupportEnv(t)
	var web string
	require.NoError(t, e.pool.QueryRow(bg, "SELECT name FROM resource WHERE id = $1", e.f.ResourceID).Scan(&web))
	for name, ask := range map[string]func(user uuid.UUID) access.Approval{
		"access": func(user uuid.UUID) access.Approval { return e.access(t, user) },
		"plan": func(user uuid.UUID) access.Approval {
			a, err := e.svc.ProposePlan(bg, e.run(t, user), access.PlanInput{Reason: "x", Steps: planSteps(web, "make deploy")})
			require.NoError(t, err)
			require.Equal(t, access.StatusPending, a.Status)
			return a
		},
	} {
		a := ask(e.support)
		for _, via := range []string{sdk.ViaOnCall, "bot"} {
			vote := sdk.Vote{UserID: e.f.OwnerID, Decision: sdk.VoteApprove, Via: via}
			require.ErrorIs(t, e.addVote(a.ID, vote), sdk.ErrNotEligible, "%s, %s", name, via)
		}
		assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID), name)
		_, err := e.svc.Decide(bg, e.as(e.f.OwnerID), a.ID, true, "")
		require.NoError(t, err, "the vote of the person, %s", name)
	}
	for _, via := range []string{sdk.ViaOnCall, "bot"} {
		require.NoError(t, e.addVote(e.access(t, e.f.MemberID).ID, sdk.Vote{UserID: e.f.OwnerID, Decision: sdk.VoteApprove, Via: via}), "a regular member")
	}
}

// TestExpiredRequesterNoSystemVote: once the access has expired, and while the row is still
// there, no vote of a module counts on what support asked for, whoever it names. Nor does
// that of an approver whom a module added. The customer denies it.
func TestExpiredRequesterNoSystemVote(t *testing.T) {
	for name, ask := range map[string]func(t *testing.T, e supportEnv, user uuid.UUID) access.Approval{
		"access":  func(t *testing.T, e supportEnv, user uuid.UUID) access.Approval { return e.access(t, user) },
		"command": func(t *testing.T, e supportEnv, user uuid.UUID) access.Approval { return e.commandOf(t, user) },
		"rule of a module": func(t *testing.T, e supportEnv, user uuid.UUID) access.Approval {
			e.rule.notify = []uuid.UUID{e.f.AdminID}
			e.ruled(t)
			return e.access(t, user)
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSupportEnv(t)
			added := func(user uuid.UUID) access.Approval {
				a := ask(t, e, user)
				require.NoError(t, inOrg(e.pool, e.f.OrgID, func(tx pgx.Tx) error {
					return e.svc.Approvals().AddApprovers(bg, tx, a.ID, []uuid.UUID{e.f.OtherMemberID}, sdk.ViaOnCall)
				}))
				return a
			}
			vote := func(user uuid.UUID, decision string) sdk.Vote {
				return sdk.Vote{UserID: user, Decision: decision, Via: sdk.ViaOnCall}
			}
			a := added(e.support)
			e.expire(t)
			for _, decision := range []string{sdk.VoteApprove, sdk.VoteDeny} {
				require.NoError(t, e.addVote(added(e.f.MemberID).ID, vote(e.f.OtherMemberID, decision)), "a regular member")
			}
			before := dbtest.Rows(t, e.pool, e.f.OrgID)
			for _, user := range []uuid.UUID{e.f.OtherMemberID, e.f.OwnerID, e.support} {
				for _, decision := range []string{sdk.VoteApprove, sdk.VoteDeny} {
					require.ErrorIs(t, e.addVote(a.ID, vote(user, decision)), sdk.ErrNotEligible)
				}
			}
			_, err := e.svc.Decide(bg, e.as(e.f.OtherMemberID), a.ID, true, "")
			require.ErrorIs(t, err, apperr.ErrPermissionDenied, "the added approver in person")
			assert.Equal(t, before, dbtest.Rows(t, e.pool, e.f.OrgID), "no vote, grant or event")
			assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID))
			_, err = e.svc.Decide(bg, e.as(e.f.OwnerID), a.ID, false, "")
			require.NoError(t, err)
			assert.Equal(t, access.StatusDenied, status(t, e.pool, a.ID))
		})
	}
}
