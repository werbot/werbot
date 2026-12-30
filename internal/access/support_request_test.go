package access_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// everybody are the requesters of a policy for all people and agents.
const everybody = `{"all_users": true, "all_agents": true}`

// ask is an access request for the resource by p, with break-glass or not.
func (e supportEnv) ask(p principal.Principal, breakGlass bool) (access.Approval, error) {
	return e.svc.CreateRequest(bg, p, access.CreateRequestInput{ResourceID: &e.f.ResourceID, Duration: time.Hour, Reason: "x", BreakGlass: breakGlass})
}

// run is the principal of a run of a new agent of sponsor.
func (e supportEnv) run(t *testing.T, sponsor uuid.UUID) principal.Principal {
	t.Helper()
	return runPrincipal(t, e.pool, e.f, sponsor, "agent-"+sponsor.String()[24:])
}

// commandOf is the command of commandInput by user.
func (e supportEnv) commandOf(t *testing.T, user uuid.UUID) access.Approval {
	t.Helper()
	in := commandInput(e.f)
	in.UserID = user
	return requestCommand(t, e.svc, in)
}

// TestSupportRequestNeedsPerson: what a policy approves by itself for a regular member waits
// for a person when support, or an agent of it, asks. Owner and admin decide when the policy
// names nobody, and the vote gives the grant.
func TestSupportRequestNeedsPerson(t *testing.T) {
	for name, policy := range map[string]func(t *testing.T, e supportEnv){
		"auto":      func(t *testing.T, e supportEnv) { setPolicy(t, e.pool, e.policy, "mode = 'auto'") },
		"condition": func(t *testing.T, e supportEnv) { setPolicy(t, e.pool, e.policy, "auto_condition = 'true'") },
		"condition, the owner named": func(t *testing.T, e supportEnv) {
			setPolicy(t, e.pool, e.policy, "auto_condition = 'true'")
			e.approvers(t, "users", e.f.OwnerID)
		},
		"auto and a condition": func(t *testing.T, e supportEnv) {
			setPolicy(t, e.pool, e.policy, "mode = 'auto'")
			second := e.f.ApprovalPolicy(t, e.pool, "second", access.ModeManual, onResource(e.f.ResourceID), everybody, noOne)
			setPolicy(t, e.pool, second, "auto_condition = 'true'")
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newSupportEnv(t)
			setPolicy(t, e.pool, e.policy, "requesters = '"+everybody+"'")
			policy(t, e)
			in := access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x"}
			for who, ps := range map[string][2]principal.Principal{
				"person": {e.f.Principal(e.f.MemberID), e.as(e.support)},
				"agent":  {e.run(t, e.f.MemberID), e.run(t, e.support)},
			} {
				e.q.Reset()
				a, err := e.svc.CreateRequest(bg, ps[0], in)
				require.NoError(t, err)
				require.Equal(t, access.StatusApproved, a.Status, "%s of the organization", who)

				a, err = e.svc.CreateRequest(bg, ps[1], in)
				require.NoError(t, err)
				assert.Equal(t, access.StatusPending, a.Status, "%s of support", who)
				assert.Empty(t, grants(t, e.pool, a.ID))
				assert.Contains(t, e.q.To("access_request"), emailOf(t, e.pool, e.f.OwnerID), "the owner is asked")
				_, err = e.svc.Decide(bg, e.as(e.f.OwnerID), a.ID, true, "")
				require.NoError(t, err)
				assert.Len(t, grants(t, e.pool, a.ID), 1)
			}
		})
	}

	t.Run("nobody can decide", func(t *testing.T) {
		e := newSupportEnv(t)
		setPolicy(t, e.pool, e.policy, "mode = 'auto'")
		disable(t, e.pool, e.f.OrgID, e.f.OwnerID)
		disable(t, e.pool, e.f.OrgID, e.f.AdminID)
		e.newSupport(t) // a second person of support is nobody too
		a, err := e.ask(e.f.Principal(e.f.MemberID), false)
		require.NoError(t, err)
		require.Equal(t, access.StatusApproved, a.Status)
		e.refused(t, "no one can approve this request", func() error { _, err := e.ask(e.as(e.support), false); return err })
	})
	t.Run("no policy", func(t *testing.T) {
		e := newSupportEnv(t)
		setPolicy(t, e.pool, e.policy, `requesters = '{}'`)
		e.refused(t, "no approval policy matches this request", func() error { _, err := e.ask(e.as(e.support), false); return err })
	})
	t.Run("rule of a module that approves without a vote", func(t *testing.T) {
		e := newSupportEnv(t)
		e.ruled(t)
		e.rule.evaluate = func(a sdk.Approval, _ json.RawMessage, _ []sdk.Vote) (sdk.Evaluation, error) {
			return sdk.Evaluation{Status: sdk.ApprovalApproved, Step: a.Step}, nil
		}
		e.refused(t, "no one can approve this request", func() error { _, err := e.ask(e.as(e.support), false); return err })
	})
}

// refused asserts that ask fails with text and stores and sends nothing.
func (e supportEnv) refused(t *testing.T, text string, ask func() error) {
	t.Helper()
	e.q.Reset()
	before := dbtest.Rows(t, e.pool, e.f.OrgID)
	require.ErrorContains(t, ask(), text)
	assert.Equal(t, before, dbtest.Rows(t, e.pool, e.f.OrgID))
	assert.Empty(t, e.q.Sent())
}

// TestSupportSystemVoteRefused: no vote of a module counts on a request of support, neither
// for the requester on call nor in the name of a person who may decide; at the creation,
// later, on a command and under a rule. The vote of the same person counts.
func TestSupportSystemVoteRefused(t *testing.T) {
	onCall := func(user uuid.UUID, decision string) sdk.Vote {
		return sdk.Vote{UserID: user, Decision: decision, Via: sdk.ViaOnCall}
	}
	e := newSupportEnv(t)
	hook, _ := hookOn(e.svc)
	var voteErr error
	voter := func(name string) func(context.Context, pgx.Tx, sdk.Approval) error {
		return func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
			v := onCall(a.RequesterUserID, sdk.VoteApprove)
			if name == "owner" {
				v.UserID = e.f.OwnerID
			}
			voteErr = e.svc.Approvals().AddVote(ctx, tx, a.ID, v)
			return nil
		}
	}
	for _, name := range []string{"requester", "owner"} {
		hook.set(voter(name))
		a, err := e.ask(e.f.Principal(e.f.MemberID), false)
		require.NoError(t, err)
		require.NoError(t, voteErr)
		require.Equal(t, access.StatusApproved, a.Status, "a regular member, vote of %s", name)
		a, err = e.ask(e.as(e.support), false)
		require.NoError(t, err, "the request stays with the people")
		assert.ErrorIs(t, voteErr, sdk.ErrNotEligible, name)
		assert.Equal(t, access.StatusPending, a.Status, name)
		assert.Empty(t, grants(t, e.pool, a.ID))
	}
	hook.set(nil)

	asksAccess := func(user uuid.UUID) access.Approval { return e.access(t, user) }
	asksCommand := func(user uuid.UUID) access.Approval { return e.commandOf(t, user) }
	for name, ask := range map[string]func(uuid.UUID) access.Approval{"access": asksAccess, "command": asksCommand} {
		for _, decision := range []string{sdk.VoteApprove, sdk.VoteDeny} {
			require.NoError(t, e.addVote(ask(e.f.MemberID).ID, onCall(e.f.OwnerID, decision)), "a regular member")
			a := ask(e.support)
			before := dbtest.Rows(t, e.pool, e.f.OrgID)
			for _, user := range []uuid.UUID{e.f.OwnerID, e.support} {
				require.ErrorIs(t, e.addVote(a.ID, onCall(user, decision)), sdk.ErrNotEligible, "%s, %s", name, decision)
			}
			assert.Equal(t, before, dbtest.Rows(t, e.pool, e.f.OrgID))
			require.NoError(t, e.svc.Approvals().Decide(orgOf(e.f), a.ID, e.f.OwnerID, decision, "", "jira"), "the vote of the person")
		}
	}

	e.rule.notify = []uuid.UUID{e.f.AdminID}
	e.ruled(t)
	a := e.access(t, e.support)
	_, err := e.svc.Decide(bg, e.as(e.f.AdminID), a.ID, true, "")
	require.NoError(t, err)
	require.ErrorIs(t, e.addVote(a.ID, onCall(e.f.OwnerID, sdk.VoteApprove)), sdk.ErrNotEligible, "the second vote of a rule")
	assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID))
	_, err = e.svc.Decide(bg, e.as(e.f.OwnerID), a.ID, true, "")
	require.NoError(t, err)
	assert.Equal(t, access.StatusApproved, status(t, e.pool, a.ID))
}

// TestSupportNoBreakGlass: break-glass is refused in the method, by the mark of the principal,
// and in the service, by the membership; without it the same request is stored.
func TestSupportNoBreakGlass(t *testing.T) {
	e := newSupportEnv(t)
	setPolicy(t, e.pool, e.policy, "break_glass = true")
	const text = "support access cannot use break-glass"
	h := access.NewAccessRequestHandler(e.svc)
	rpc := func(p principal.Principal, breakGlass bool) error {
		_, err := h.CreateRequest(principal.With(bg, p), connect.NewRequest(&werbotv1.CreateRequestRequest{ResourceId: e.f.ResourceID.String(),
			Reason: "x", BreakGlass: breakGlass}))
		return err
	}
	require.NoError(t, rpc(e.f.Principal(e.f.MemberID), true), "a regular member")

	marked := e.f.Principal(e.f.MemberID) // the mark alone, on a member whom the service lets through
	marked.SupportRequestID = new(uuid.New())
	e.refused(t, text, func() error { return rpc(marked, true) })
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(rpc(marked, true)))
	e.refused(t, text, func() error { _, err := e.ask(e.as(e.support), true); return err }) // the membership alone
	e.refused(t, text, func() error { return rpc(e.as(e.support), true) })
	require.NoError(t, rpc(e.as(e.support), false))
	assert.Equal(t, 1, e.pendingOf(t, e.support))
}

// pendingOf counts the pending approvals of user.
func (e supportEnv) pendingOf(t *testing.T, user uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, "SELECT count(*) FROM approval WHERE requester_user_id = $1 AND status = 'pending'", user).Scan(&n))
	return n
}

// TestSupportSecondRequest: each request waits for its own decision.
func TestSupportSecondRequest(t *testing.T) {
	e := newSupportEnv(t)
	first, second := e.access(t, e.support), e.access(t, e.support)
	_, err := e.svc.Decide(bg, e.as(e.f.OwnerID), first.ID, true, "")
	require.NoError(t, err)
	assert.Len(t, grants(t, e.pool, first.ID), 1)
	assert.Equal(t, access.StatusPending, status(t, e.pool, second.ID))
	assert.Empty(t, grants(t, e.pool, second.ID))
	third := e.access(t, e.support)
	assert.Empty(t, grants(t, e.pool, third.ID), "nor does an approved one decide the next")
}

// TestSupportApprovalPolicyOnlyRoutes: an approval policy for everybody, for a team of the
// person or for the person says who decides, and gives nothing by itself.
func TestSupportApprovalPolicyOnlyRoutes(t *testing.T) {
	for name, requesters := range map[string]func(t *testing.T, e supportEnv) string{
		"everybody": func(*testing.T, supportEnv) string { return allUsers },
		"team": func(t *testing.T, e supportEnv) string {
			return `{"teams": ["` + dbtest.Team(t, e.pool, e.f.OrgID, e.support).String() + `"]}`
		},
		"person": func(_ *testing.T, e supportEnv) string { return `{"users": ["` + e.support.String() + `"]}` },
	} {
		t.Run(name, func(t *testing.T) {
			e := newSupportEnv(t)
			setPolicy(t, e.pool, e.policy, "mode = 'auto', requesters = '"+requesters(t, e)+"'")
			a := e.access(t, e.support)
			assert.Empty(t, grants(t, e.pool, a.ID))
			var all int
			require.NoError(t, e.pool.QueryRow(bg, "SELECT count(*) FROM access_grant WHERE user_id = $1", e.support).Scan(&all))
			assert.Zero(t, all)
			_, err := e.svc.Decide(bg, e.as(e.f.AdminID), a.ID, true, "")
			require.NoError(t, err)
		})
	}
}
