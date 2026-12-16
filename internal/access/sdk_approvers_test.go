package access_test

import (
	"bytes"
	"encoding/json"
	"slices"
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

// stepApprovers returns the approval_approver rows of id as "step:user:source".
func stepApprovers(t *testing.T, e ruleEnv, id uuid.UUID) []string {
	t.Helper()
	rows, err := e.pool.Query(bg, "SELECT step || ':' || user_id || ':' || source FROM approval_approver WHERE approval_id = $1 ORDER BY step, user_id", id)
	require.NoError(t, err)
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}

func TestAddApprovers(t *testing.T) {
	e := newRuleEnv(t)
	setPolicy(t, e.pool, e.policy, "rule = NULL")
	ap := e.svc.Approvals()
	a := pending(t, e.svc, e.f, e.f.MemberID)
	add := func(org uuid.UUID, users []uuid.UUID, source string) error {
		return inOrg(e.pool, org, func(tx pgx.Tx) error { return ap.AddApprovers(bg, tx, a.ID, users, source) })
	}
	u5 := e.f.OtherMemberID
	_, err := e.svc.Decide(bg, e.f.Principal(u5), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrNotFound, "control: u5 is no approver by policy")

	assert.ErrorIs(t, add(e.f.OrgID, []uuid.UUID{u5}, "Bad"), sdk.ErrInvalidArgument)
	assert.ErrorIs(t, add(dbtest.Org(t, e.pool), []uuid.UUID{u5}, "oncall"), sdk.ErrNotFound)
	e.q.Reset()
	require.NoError(t, add(e.f.OrgID, []uuid.UUID{u5, e.f.MemberID, uuid.New()}, "oncall"))
	assert.Equal(t, []string{"0:" + u5.String() + ":oncall"}, stepApprovers(t, e, a.ID), "not the requester, not a stranger")
	assert.Equal(t, []string{emailOf(t, e.pool, u5)}, e.q.To("access_request"))
	assert.Equal(t, []map[string]any{{"user_ids": []any{u5.String()}, "source": "oncall"}},
		eventData(t, e.pool, "access.request.approvers_add", a.ID))
	require.NoError(t, add(e.f.OrgID, []uuid.UUID{u5}, "oncall"))
	assert.Len(t, e.q.To("access_request"), 1, "an approver added again is not mailed again")

	_, err = e.svc.Decide(bg, e.f.Principal(u5), a.ID, true, "")
	require.NoError(t, err, "the core rule lets an added approver decide")
	assert.Equal(t, access.StatusApproved, status(t, e.pool, a.ID))
	assert.ErrorIs(t, add(e.f.OrgID, []uuid.UUID{e.f.AdminID}, "oncall"), sdk.ErrNotPending)
}

// TestAddApproversRule: under a module rule an added approver votes on the
// step they were added to and on no other.
func TestAddApproversRule(t *testing.T) {
	e := newRuleEnv(t)
	u5, u6 := e.f.OtherMemberID, dbtest.User(t, e.pool, e.f.OrgID, principal.RoleMember)
	e.rule.set(func(r *testRule) {
		r.eligible = onlyUsers()
		r.evaluate = func(_ sdk.Approval, _ json.RawMessage, votes []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalPending, Step: min(len(votes), 1), Notify: []uuid.UUID{e.f.AdminID}}, nil
		}
	})
	a := e.pending(t)
	require.NoError(t, inOrg(e.pool, e.f.OrgID, func(tx pgx.Tx) error {
		return e.svc.Approvals().AddApprovers(bg, tx, a.ID, []uuid.UUID{u5, u6}, "oncall")
	}))
	_, err := e.svc.Decide(bg, e.f.Principal(u5), a.ID, true, "")
	require.NoError(t, err, "added to step 0")
	_, step, _, _ := e.row(t, a.ID)
	require.Equal(t, 1, step)
	_, err = e.svc.Decide(bg, e.f.Principal(u6), a.ID, true, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied)
	assert.ErrorContains(t, err, "you cannot decide this request")
}

func TestResolveSubjects(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	removed := dbtest.User(t, pool, f.OrgID, principal.RoleMember)
	_, err := pool.Exec(bg, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", f.OrgID, removed)
	require.NoError(t, err)
	disable(t, pool, f.OrgID, f.AdminID)
	team := dbtest.Team(t, pool, f.OrgID, f.MemberID, f.OtherMemberID, f.AdminID)
	other := dbtest.Seed(t, pool)
	foreignTeam := dbtest.Team(t, pool, other.OrgID, other.MemberID)
	dual := dbtest.User(t, pool, f.OrgID, principal.RoleMember) // a member of both organizations
	_, err = pool.Exec(bg, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", other.OrgID, dual)
	require.NoError(t, err)
	dualTeam := dbtest.Team(t, pool, other.OrgID, dual)
	var got []uuid.UUID
	require.NoError(t, inOrg(pool, f.OrgID, func(tx pgx.Tx) (err error) {
		got, err = svc.Approvals().ResolveSubjects(bg, tx, f.OrgID, sdk.Subjects{
			Users: []uuid.UUID{f.MemberID, f.OwnerID, removed, other.OwnerID, uuid.New()},
			Teams: []uuid.UUID{team, foreignTeam, dualTeam, uuid.New()}})
		return err
	}))
	want := []uuid.UUID{f.OwnerID, f.MemberID, f.OtherMemberID}
	slices.SortFunc(want, func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) })
	assert.Equal(t, want, got, "enabled members once, ascending; the rest skipped")
}

func TestSetPolicyRule(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	manual := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	auto := f.ApprovalPolicy(t, pool, "auto", access.ModeAuto, onResource(f.ResourceID), allUsers, noOne)
	set := func(org, id uuid.UUID, rule string) error {
		return inOrg(pool, org, func(tx pgx.Tx) error { return svc.Approvals().SetPolicyRule(bg, tx, org, id, rule) })
	}
	rule := func() (r *string) {
		require.NoError(t, pool.QueryRow(bg, "SELECT rule FROM approval_policy WHERE id = $1", manual).Scan(&r))
		return r
	}
	require.NoError(t, set(f.OrgID, manual, "chain"))
	assert.Equal(t, new("chain"), rule())
	require.NoError(t, set(f.OrgID, manual, ""))
	assert.Nil(t, rule())
	err := set(f.OrgID, auto, "chain")
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	assert.ErrorContains(t, err, "approval rules apply only to manual policies")
	require.NoError(t, inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
		require.ErrorIs(t, svc.Approvals().SetPolicyRule(bg, tx, f.OrgID, auto, "chain"), sdk.ErrInvalidArgument)
		return svc.Approvals().SetPolicyRule(bg, tx, f.OrgID, manual, "chain")
	}), "the module's tx goes on after a refusal")
	assert.Equal(t, new("chain"), rule())
	require.NoError(t, set(f.OrgID, manual, ""))
	assert.ErrorIs(t, set(dbtest.Org(t, pool), manual, "chain"), sdk.ErrNotFound)
	for _, bad := range []string{"Bad", "core"} {
		assert.ErrorIs(t, set(f.OrgID, manual, bad), sdk.ErrInvalidArgument, bad)
	}
	assert.Nil(t, rule())
}

// TestExplainAddedApprover: an approver a module added to a command
// approval may have it explained, like a policy approver.
func TestExplainAddedApprover(t *testing.T) {
	x := newExplainEnv(t)
	a := x.ask(t, "systemctl restart nginx")
	u5 := x.f.OtherMemberID
	_, err := x.svc.ExplainCommand(bg, x.f.Principal(u5), a.ID)
	require.ErrorIs(t, err, apperr.ErrNotFound, "control: no approver yet")
	require.NoError(t, inOrg(x.pool, x.f.OrgID, func(tx pgx.Tx) error {
		return x.svc.Approvals().AddApprovers(bg, tx, a.ID, []uuid.UUID{u5}, "oncall")
	}))
	got, err := x.svc.ExplainCommand(bg, x.f.Principal(u5), a.ID)
	require.NoError(t, err)
	assert.NotEmpty(t, got.Text)
}
