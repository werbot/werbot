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
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk"
)

// sponsorEnv is an organization whose member sponsors a running agent and
// is, with bob, an approver of the agents' requests to the fixture resource.
type sponsorEnv struct {
	*explainEnv
	sys         *pgxpool.Pool // werbot_system: test SQL
	bob, policy uuid.UUID
}

func newSponsorEnv(t *testing.T) sponsorEnv {
	t.Helper()
	x := newExplainEnv(t)
	bob := x.f.OtherMemberID
	return sponsorEnv{x, dbtest.SystemPool(t, x.pool), bob, x.f.ApprovalPolicy(t, x.pool, "agents", access.ModeManual, onResource(x.f.ResourceID),
		`{"all_agents": true}`, `{"users": ["`+x.f.MemberID.String()+`", "`+bob.String()+`"]}`)}
}

func (e sponsorEnv) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	_, err := e.sys.Exec(bg, sql, args...)
	require.NoError(t, err)
}

// ask are the ways the agent asks: each call makes a new request.
func (e sponsorEnv) ask() map[string]func() (access.Approval, error) {
	return map[string]func() (access.Approval, error){
		"command": func() (access.Approval, error) {
			return e.svc.RequestCommandApproval(bg, e.command(e.f.ResourceID, "make "+uuid.NewString()))
		},
		"access": func() (access.Approval, error) {
			return e.svc.CreateRequest(bg, e.p, access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x"})
		},
		"plan": func() (access.Approval, error) {
			return e.svc.ProposePlan(bg, e.p, access.PlanInput{Steps: planSteps("web", "make deploy")})
		},
	}
}

// requireDecider checks that every path agrees on whether user may decide
// the pending request a: its view, the list to approve, the explanation and,
// for one who may not, the refused votes, which leave a pending.
func (e sponsorEnv) requireDecider(t *testing.T, a access.Approval, user uuid.UUID, may bool) {
	t.Helper()
	v, err := e.svc.GetRequest(bg, e.f.Principal(user), a.ID)
	require.NoError(t, err)
	assert.Equal(t, may, v.CanDecide, "view")
	assert.Equal(t, may, len(toApprove(t, e.svc, e.f, user)) == 1, "to approve")
	if a.Kind != access.KindAccess {
		_, err = e.svc.ExplainCommand(bg, e.f.Principal(user), a.ID)
		assert.Equal(t, may, err == nil, "explain: %v", err)
	}
	if may {
		return
	}
	for _, approve := range []bool{true, false} {
		_, err = e.svc.Decide(bg, e.f.Principal(user), a.ID, approve, "")
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, "approve %v", approve)
	}
	assert.Empty(t, votes(t, e.sys, a.ID))
	require.Equal(t, access.StatusPending, status(t, e.sys, a.ID))
}

// TestSponsorYieldsToSecondApprover: while bob may approve, the sponsor may
// not and gets no mail; once bob is disabled or removed the sponsor decides
// the same request.
func TestSponsorYieldsToSecondApprover(t *testing.T) {
	leave := map[string]string{
		"disabled": "UPDATE membership SET disabled_at = now(), disabled_reason = 'scim' WHERE user_id = $1",
		"removed":  "DELETE FROM membership WHERE user_id = $1",
	}
	for how, sql := range leave {
		for _, kind := range []string{"command", "access", "plan"} {
			t.Run(how+" "+kind, func(t *testing.T) {
				t.Parallel()
				e := newSponsorEnv(t)
				a, err := e.ask()[kind]()
				require.NoError(t, err)
				assert.Equal(t, []string{emailOf(t, e.sys, e.bob)}, e.q.To("access_request"))
				e.requireDecider(t, a, e.f.MemberID, false)
				e.requireDecider(t, a, e.bob, true)

				e.exec(t, sql, e.bob)
				e.requireDecider(t, a, e.f.MemberID, true)
				got, err := e.svc.Decide(bg, e.f.Principal(e.f.MemberID), a.ID, true, "")
				require.NoError(t, err)
				assert.Equal(t, access.StatusApproved, got.Status)
			})
		}
	}
}

// TestSponsorAloneUntilSecondApprover: a request made while the sponsor is
// the only approver goes to the sponsor; an approver who joins later takes
// it over.
func TestSponsorAloneUntilSecondApprover(t *testing.T) {
	for _, kind := range []string{"command", "access", "plan"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			e := newSponsorEnv(t)
			disable(t, e.sys, e.f.OrgID, e.bob)
			a, err := e.ask()[kind]()
			require.NoError(t, err)
			assert.Equal(t, []string{emailOf(t, e.sys, e.f.MemberID)}, e.q.To("access_request"))
			e.requireDecider(t, a, e.f.MemberID, true)

			e.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE user_id = $1", e.bob)
			e.requireDecider(t, a, e.f.MemberID, false)
			_, err = e.svc.Decide(bg, e.f.Principal(e.bob), a.ID, true, "")
			require.NoError(t, err)
		})
	}
}

// TestSponsorAloneFourEyes: with four eyes a request only the sponsor could
// approve is refused and nothing is stored.
func TestSponsorAloneFourEyes(t *testing.T) {
	e := newSponsorEnv(t)
	disable(t, e.sys, e.f.OrgID, e.bob)
	for kind, ask := range e.ask() {
		setPolicy(t, e.sys, e.policy, "four_eyes = false")
		_, err := ask()
		require.NoError(t, err, "positive control: %s", kind)
		before := approvals(t, e.sys)
		setPolicy(t, e.sys, e.policy, "four_eyes = true")
		_, err = ask()
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, kind)
		assert.ErrorContains(t, err, "no one can approve this request", kind)
		assert.Equal(t, before, approvals(t, e.sys), kind)
	}
}

// TestSponsorReadError: when the members or the approvers cannot be read,
// the sponsor's vote fails and decides nothing.
func TestSponsorReadError(t *testing.T) {
	for _, table := range []string{"team_member", "approval_approver", "approval_policy"} {
		t.Run(table, func(t *testing.T) {
			t.Parallel()
			e := newSponsorEnv(t)
			disable(t, e.sys, e.f.OrgID, e.bob)
			a, err := e.ask()["command"]()
			require.NoError(t, err)
			sponsor := e.f.Principal(e.f.MemberID)

			owner := dbtest.OwnerPool(t, e.pool)
			_, err = owner.Exec(bg, "ALTER TABLE "+table+" RENAME TO unreadable")
			require.NoError(t, err)
			_, err = e.svc.Decide(bg, sponsor, a.ID, true, "")
			require.Error(t, err)
			_, err = e.svc.GetRequest(bg, sponsor, a.ID)
			require.Error(t, err)
			assert.Equal(t, access.StatusPending, status(t, e.sys, a.ID))
			assert.Empty(t, votes(t, e.sys, a.ID))

			_, err = owner.Exec(bg, "ALTER TABLE unreadable RENAME TO "+table)
			require.NoError(t, err)
			_, err = e.svc.Decide(bg, sponsor, a.ID, true, "")
			require.NoError(t, err, "positive control: readable again")
		})
	}
}

// TestSponsorYieldsToAddedApprover: an approver a hook adds to the request
// of a lone sponsor's agent gets the mail and the decision in their place.
func TestSponsorYieldsToAddedApprover(t *testing.T) {
	e := newSponsorEnv(t)
	setPolicy(t, e.sys, e.policy, `approvers = '{"users": ["`+e.f.MemberID.String()+`"]}'`)
	h, active := hookOn(e.svc)
	h.fn = func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
		return e.svc.Approvals().AddApprovers(ctx, tx, a.ID, []uuid.UUID{e.bob}, "rota")
	}
	a, err := e.ask()["command"]()
	require.NoError(t, err)
	assert.Equal(t, []string{emailOf(t, e.sys, e.bob)}, e.q.To("access_request"))
	e.requireDecider(t, a, e.f.MemberID, false)
	e.requireDecider(t, a, e.bob, true)
	_, err = e.svc.Decide(bg, e.f.Principal(e.bob), a.ID, true, "")
	require.NoError(t, err)

	active.Store(false)
	a, err = e.ask()["command"]()
	require.NoError(t, err)
	e.requireDecider(t, a, e.f.MemberID, true)
}

// TestSponsorNeverVotesUnderRule: a module rule may need several approvals;
// the sponsor gives none of them, also when nobody else is eligible, and
// nobody votes twice.
func TestSponsorNeverVotesUnderRule(t *testing.T) {
	e := newRuleEnv(t)
	sys := dbtest.SystemPool(t, e.pool)
	agents := e.f.ApprovalPolicy(t, sys, "agents", access.ModeManual, onResource(e.f.ResourceID), `{"all_agents": true}`, noOne)
	setPolicy(t, sys, agents, "rule = 'fake'")
	in := commandInput(e.f)
	in.UserID, in.AgentRunID = e.f.OwnerID, agentRunOf(t, sys, e.f, e.f.OwnerID, "a1")
	a, err := e.svc.RequestCommandApproval(bg, in)
	require.NoError(t, err)
	vote := func(user uuid.UUID) error {
		_, err := e.svc.Decide(bg, e.f.Principal(user), a.ID, true, "")
		return err
	}

	e.rule.set(func(r *testRule) { r.eligible = onlyUsers(e.f.OwnerID) })
	require.ErrorIs(t, vote(e.f.OwnerID), apperr.ErrPermissionDenied, "the only one eligible")
	e.rule.set(func(r *testRule) { r.eligible = nil })
	require.NoError(t, vote(e.f.AdminID), "positive control: the first of two approvals")
	require.ErrorIs(t, vote(e.f.AdminID), apperr.ErrFailedPrecondition, "the same person again")
	require.ErrorIs(t, vote(e.f.OwnerID), apperr.ErrPermissionDenied, "the second approval")
	assert.Equal(t, access.StatusPending, status(t, sys, a.ID))
	assert.Len(t, votes(t, sys, a.ID), 1)
}
