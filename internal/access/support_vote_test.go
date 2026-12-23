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
	"github.com/werbot/werbot/sdk"
)

// supportVote is one way to vote: ask makes the approval, by is the person of the
// customer who may vote the same way and vote casts the vote.
type supportVote struct {
	ask     func(t *testing.T, e supportEnv) access.Approval
	by      func(e supportEnv) uuid.UUID
	vote    func(e supportEnv, id, user uuid.UUID) error
	refusal error
}

// TestSupportNeverApproves: a temporary member of support has no vote, whatever
// names it, on each way a vote takes. The approval stays as it is, and a person of
// the customer votes on the same one the same way.
func TestSupportNeverApproves(t *testing.T) {
	admin := func(e supportEnv) uuid.UUID { return e.f.AdminID }
	member := func(e supportEnv) uuid.UUID { return e.f.OtherMemberID }
	ofMember := func(t *testing.T, e supportEnv) access.Approval { return e.access(t, e.f.MemberID) }
	decide := func(approve bool) func(supportEnv, uuid.UUID, uuid.UUID) error {
		return func(e supportEnv, id, user uuid.UUID) error {
			_, err := e.svc.Decide(bg, e.as(user), id, approve, "")
			return err
		}
	}
	module := func(via, decision string) func(supportEnv, uuid.UUID, uuid.UUID) error {
		return func(e supportEnv, id, user uuid.UUID) error {
			return e.svc.Approvals().Decide(orgOf(e.f), id, user, decision, "", via)
		}
	}
	onCall := func(e supportEnv, id, user uuid.UUID) error {
		return e.addVote(id, sdk.Vote{UserID: user, Decision: sdk.VoteApprove, Via: sdk.ViaOnCall})
	}
	chat := func(t *testing.T, e supportEnv) access.Approval {
		setPolicy(t, e.pool, e.policy, "chat_approve = true")
		return e.access(t, e.f.MemberID)
	}
	denied := apperr.ErrPermissionDenied
	for name, c := range map[string]supportVote{
		"RPC, by role":              {ofMember, admin, decide(true), denied},
		"RPC, deny by role":         {ofMember, admin, decide(false), denied},
		"RPC, a command":            {func(t *testing.T, e supportEnv) access.Approval { return e.command(t) }, admin, decide(true), denied},
		"RPC, a plan":               {func(t *testing.T, e supportEnv) access.Approval { return e.plan(t) }, admin, decide(true), denied},
		"chat button":               {chat, admin, module("slack", sdk.VoteApprove), sdk.ErrNotEligible},
		"chat button, deny":         {chat, admin, module("slack", sdk.VoteDeny), sdk.ErrNotEligible},
		"ticket":                    {ofMember, admin, module("jira", sdk.VoteApprove), sdk.ErrNotEligible},
		"ticket, deny":              {ofMember, admin, module("jira", sdk.VoteDeny), sdk.ErrNotEligible},
		"vote of a module, on call": {ofMember, admin, onCall, sdk.ErrNotEligible},
		"named in the policy": {func(t *testing.T, e supportEnv) access.Approval {
			e.approvers(t, "users", e.support, e.f.OtherMemberID)
			return e.access(t, e.f.MemberID)
		}, member, decide(true), denied},
		"its team named in the policy": {func(t *testing.T, e supportEnv) access.Approval {
			e.approvers(t, "teams", dbtest.Team(t, e.pool, e.f.OrgID, e.support, e.f.OtherMemberID))
			return e.access(t, e.f.MemberID)
		}, member, decide(true), denied},
		"added on call": {func(t *testing.T, e supportEnv) access.Approval {
			a := e.access(t, e.f.MemberID)
			require.NoError(t, inOrg(e.pool, e.f.OrgID, func(tx pgx.Tx) error {
				return e.svc.Approvals().AddApprovers(bg, tx, a.ID, []uuid.UUID{e.support, e.f.OtherMemberID}, sdk.ViaOnCall)
			}))
			assert.Equal(t, []string{"0:" + e.f.OtherMemberID.String() + ":" + sdk.ViaOnCall}, stepApprovers(t, ruleEnv{pool: e.pool}, a.ID))
			return a
		}, member, decide(true), denied},
		"a row of an approver": {func(t *testing.T, e supportEnv) access.Approval {
			a := e.access(t, e.f.MemberID)
			_, err := e.pool.Exec(bg, `INSERT INTO approval_approver (approval_id, org_id, step, user_id, source)
				SELECT $1, $2, 0, u, 'oncall' FROM unnest($3::uuid[]) AS u`, a.ID, e.f.OrgID, []uuid.UUID{e.support, e.f.OtherMemberID})
			require.NoError(t, err)
			return a
		}, member, decide(true), denied},
		"rule of a module": {func(t *testing.T, e supportEnv) access.Approval {
			e.rule.notify = []uuid.UUID{e.support, e.f.OtherMemberID}
			e.ruled(t)
			return e.access(t, e.f.MemberID)
		}, member, decide(true), denied},
		"rule of a module, deny by role": {func(t *testing.T, e supportEnv) access.Approval {
			e.rule.notify = []uuid.UUID{e.f.AdminID}
			e.ruled(t)
			return e.access(t, e.f.MemberID)
		}, admin, decide(false), denied},
		"second person of support": {func(t *testing.T, e supportEnv) access.Approval { return e.access(t, e.newSupport(t)) }, admin, decide(true), denied},
		"own request":              {func(t *testing.T, e supportEnv) access.Approval { return e.access(t, e.support) }, admin, decide(true), denied},
		"own request, on call":     {func(t *testing.T, e supportEnv) access.Approval { return e.access(t, e.support) }, admin, onCall, sdk.ErrNotEligible},
		"after the access ended":   {func(t *testing.T, e supportEnv) access.Approval { a := e.access(t, e.f.MemberID); e.end(t); return a }, admin, decide(true), apperr.ErrNotFound},
		"chat, after it ended":     {func(t *testing.T, e supportEnv) access.Approval { a := chat(t, e); e.end(t); return a }, admin, module("slack", sdk.VoteDeny), sdk.ErrNotEligible},
		"after the access expired": {func(t *testing.T, e supportEnv) access.Approval { e.expire(t); return e.access(t, e.f.MemberID) }, admin, decide(true), apperr.ErrNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSupportEnv(t)
			a := c.ask(t, e)
			before := dbtest.Rows(t, e.pool, e.f.OrgID)
			require.ErrorIs(t, c.vote(e, a.ID, e.support), c.refusal)
			assert.Equal(t, before, dbtest.Rows(t, e.pool, e.f.OrgID), "no vote, grant or event")
			assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID))
			require.NoError(t, c.vote(e, a.ID, c.by(e)), "a person of the customer")
			assert.Len(t, votes(t, e.pool, a.ID), 1)
		})
	}
}

// TestSupportSeesNoVote: the page that the mail links to and the list of requests to
// approve offer a decision to the customer, not to support.
func TestSupportSeesNoVote(t *testing.T) {
	e := newSupportEnv(t)
	a := e.access(t, e.f.MemberID)
	for user, want := range map[uuid.UUID]bool{e.f.AdminID: true, e.support: false} {
		v, err := e.svc.GetRequest(bg, e.as(user), a.ID)
		require.NoError(t, err)
		assert.Equal(t, want, v.CanDecide)
		list, _, err := e.svc.ListRequests(bg, e.as(user), access.RequestFilter{Scope: access.ScopeToApprove})
		require.NoError(t, err)
		assert.Equal(t, want, len(list) == 1)
	}
}

// TestSupportReviewsNoBreakGlass: the review of a break-glass access takes a permanent
// member at that moment: not support, which was admin when the request was authenticated,
// also when its access has expired or ended since, nor a disabled admin.
func TestSupportReviewsNoBreakGlass(t *testing.T) {
	for name, since := range map[string]func(t *testing.T, e supportEnv) uuid.UUID{
		"access runs": func(_ *testing.T, e supportEnv) uuid.UUID { return e.support },
		"expired":     func(t *testing.T, e supportEnv) uuid.UUID { e.expire(t); return e.support },
		"ended":       func(t *testing.T, e supportEnv) uuid.UUID { e.end(t); return e.support },
		"disabled admin": func(t *testing.T, e supportEnv) uuid.UUID {
			disable(t, e.pool, e.f.OrgID, e.f.AdminID)
			return e.f.AdminID
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSupportEnv(t)
			g := breakGlassGrant(t, e.pool, e.f, e.f.MemberID)
			p := e.as(since(t, e))
			before := dbtest.Rows(t, e.pool, e.f.OrgID)
			require.ErrorIs(t, e.svc.ReviewBreakGlass(bg, p, g, "ok"), apperr.ErrPermissionDenied)
			assert.Equal(t, before, dbtest.Rows(t, e.pool, e.f.OrgID))
			var needs bool
			require.NoError(t, e.pool.QueryRow(bg, "SELECT needs_review FROM access_grant WHERE id = $1", g).Scan(&needs))
			assert.True(t, needs)
			require.NoError(t, e.svc.ReviewBreakGlass(bg, e.as(e.f.OwnerID), g, "ok"), "a permanent member")
		})
	}
}

// TestSupportStaysRequester: support asks for access as any member and gets it from a
// person of the customer; a request that only support could decide is refused.
func TestSupportStaysRequester(t *testing.T) {
	e := newSupportEnv(t)
	a := e.access(t, e.support)
	_, err := e.svc.Decide(bg, e.as(e.f.OwnerID), a.ID, true, "")
	require.NoError(t, err)
	assert.Len(t, grants(t, e.pool, a.ID), 1)
	assert.Equal(t, []string{emailOf(t, e.pool, e.support)}, e.q.To("access_decision"), "the answer to its own request")

	e.approvers(t, "users", e.support)
	before := dbtest.Rows(t, e.pool, e.f.OrgID)
	in := access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x"}
	_, err = e.svc.CreateRequest(bg, e.as(e.f.MemberID), in)
	require.ErrorContains(t, err, "no one can approve this request")
	e.ruled(t)
	e.rule.notify = []uuid.UUID{e.support}
	_, err = e.svc.CreateRequest(bg, e.as(e.f.MemberID), in)
	require.ErrorContains(t, err, "no one can approve this request", "a rule that names support only")
	assert.Equal(t, before, dbtest.Rows(t, e.pool, e.f.OrgID))

	setPolicy(t, e.pool, e.policy, "rule = NULL, approvers = '{}'")
	e.expire(t)
	_, err = e.svc.CreateRequest(bg, e.as(e.support), in)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "after the access expired")
}

// TestExpiredRequester: a request whose requester has expired is not approved, under
// the policy and under the rule of a module, where one vote was in time. The customer
// denies it, and no mail goes to nobody.
func TestExpiredRequester(t *testing.T) {
	for _, ruled := range []bool{false, true} {
		e := newSupportEnv(t)
		if ruled {
			e.rule.notify = []uuid.UUID{e.f.AdminID}
			e.ruled(t)
		}
		a := e.access(t, e.support)
		if ruled {
			_, err := e.svc.Decide(bg, e.as(e.f.AdminID), a.ID, true, "")
			require.NoError(t, err, "a vote in time")
		}
		e.expire(t)
		e.q.Reset()
		_, err := e.svc.Decide(bg, e.as(e.f.OwnerID), a.ID, true, "")
		require.ErrorIs(t, err, apperr.ErrPermissionDenied, "ruled: %t", ruled)
		assert.Empty(t, grants(t, e.pool, a.ID))
		assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID))
		_, err = e.svc.Decide(bg, e.as(e.f.OwnerID), a.ID, false, "")
		require.NoError(t, err)
		assert.Equal(t, access.StatusDenied, status(t, e.pool, a.ID))
		assert.Empty(t, e.q.Sent(), "ruled: %t", ruled)
	}
}
