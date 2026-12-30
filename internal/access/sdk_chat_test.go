package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// chatEnv is a pending access request of the member under the manual policy
// prod (owner and admin approve, chat approval off) with the channel kind
// slack registered.
type chatEnv struct {
	svc    *access.Service
	pool   *pgxpool.Pool
	f      dbtest.Fixture
	policy uuid.UUID
	a      access.Approval
}

func newChatEnv(t *testing.T) chatEnv {
	t.Helper()
	svc, pool, f, _, _ := newTestService(t)
	svc.AddChannelKind("slack")
	pol := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	return chatEnv{svc, pool, f, pol, pending(t, svc, f, f.MemberID)}
}

// refused asserts err is the chat refusal and the request is untouched.
func (e chatEnv) refused(t *testing.T, err error, name string) {
	t.Helper()
	require.ErrorIs(t, err, sdk.ErrNotEligible, name)
	assert.ErrorContains(t, err, "chat approval is disabled by policy", name)
	assert.Equal(t, access.StatusPending, status(t, e.pool, e.a.ID), name)
	assert.Empty(t, votes(t, e.pool, e.a.ID), name)
}

func TestHostDecideChannelRequiresChatApprove(t *testing.T) {
	e := newChatEnv(t)
	ap := e.svc.Approvals()
	e.refused(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.AdminID, sdk.VoteApprove, "ok", "slack"), "chat_approve off")

	setPolicy(t, e.pool, e.policy, "chat_approve = true")
	other := e.f.ApprovalPolicy(t, e.pool, "prod-2", access.ModeManual, onResource(e.f.ResourceID), allUsers, noOne)
	e.refused(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.AdminID, sdk.VoteApprove, "ok", "slack"), "one matching manual policy without it")

	setPolicy(t, e.pool, other, "chat_approve = true")
	require.NoError(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.AdminID, sdk.VoteApprove, "ok", "slack"), "every matching manual policy allows it")
	assert.Equal(t, access.StatusApproved, status(t, e.pool, e.a.ID))
	assert.Equal(t, []voteRow{{e.f.AdminID, 0, sdk.VoteApprove, "slack", "ok"}}, votes(t, e.pool, e.a.ID))
	var via string
	require.NoError(t, e.pool.QueryRow(bg, `SELECT data->>'via' FROM audit_event WHERE action = 'access.request.approve'
		AND target_id = $1`, e.a.ID.String()).Scan(&via))
	assert.Equal(t, "slack", via)
}

// An owner or admin may deny any request but their own, yet not through a
// channel while the policy does not allow chat approval.
func TestHostDecideChannelManagerDeny(t *testing.T) {
	e := newChatEnv(t)
	ap := e.svc.Approvals()
	e.refused(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.OwnerID, sdk.VoteDeny, "", "slack"), "owner deny through slack")
	require.NoError(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.OwnerID, sdk.VoteDeny, "", "jira"), "positive control: the same deny from no channel")
	assert.Equal(t, access.StatusDenied, status(t, e.pool, e.a.ID))
}

func TestHostDecideRejectsUIVia(t *testing.T) {
	e := newChatEnv(t)
	setPolicy(t, e.pool, e.policy, "chat_approve = true")
	ap := e.svc.Approvals()
	for _, via := range []string{sdk.ViaUI, sdk.ViaOnCall} {
		err := ap.Decide(orgOf(e.f), e.a.ID, e.f.AdminID, sdk.VoteApprove, "", via)
		require.ErrorIs(t, err, sdk.ErrInvalidArgument, via)
		assert.ErrorContains(t, err, `via "`+via+`" is reserved`)
	}
	assert.Empty(t, votes(t, e.pool, e.a.ID))
	require.NoError(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.AdminID, sdk.VoteApprove, "", "slack"), "positive control: a channel via")
}

// A via that is no registered channel keeps the stage-30 behaviour: chat
// approval is not checked.
func TestHostDecideOtherVia(t *testing.T) {
	e := newChatEnv(t)
	ap := e.svc.Approvals()
	e.refused(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.AdminID, sdk.VoteApprove, "", "slack"), "positive control: slack is gated")
	require.NoError(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.AdminID, sdk.VoteApprove, "ok", "jira"))
	assert.Equal(t, []voteRow{{e.f.AdminID, 0, sdk.VoteApprove, "jira", "ok"}}, votes(t, e.pool, e.a.ID))
}

// With chat approval on, a channel vote still needs the right to decide.
func TestChatApproveNotEligible(t *testing.T) {
	e := newChatEnv(t)
	setPolicy(t, e.pool, e.policy, "chat_approve = true")
	ap := e.svc.Approvals()
	admin2 := dbtest.User(t, e.pool, e.f.OrgID, principal.RoleAdmin)
	disable(t, e.pool, e.f.OrgID, admin2)
	for name, user := range map[string]uuid.UUID{"not an approver": e.f.OtherMemberID, "requester": e.f.MemberID, "disabled": admin2} {
		err := ap.Decide(orgOf(e.f), e.a.ID, user, sdk.VoteApprove, "", "slack")
		require.ErrorIs(t, err, sdk.ErrNotEligible, name)
		assert.ErrorContains(t, err, "you cannot decide this request", name)
	}
	assert.Empty(t, votes(t, e.pool, e.a.ID))
	require.NoError(t, ap.Decide(orgOf(e.f), e.a.ID, e.f.AdminID, sdk.VoteApprove, "", "slack"), "positive control: an approver")
}

// A module's vote in tx through a channel kind is gated the same way.
func TestAddVoteChannelRequiresChatApprove(t *testing.T) {
	e := newChatEnv(t)
	add := func() error {
		return inOrg(e.pool, e.f.OrgID, func(tx pgx.Tx) error {
			return e.svc.Approvals().AddVote(bg, tx, e.a.ID, sdk.Vote{UserID: e.f.AdminID, Decision: sdk.VoteApprove, Via: "slack"})
		})
	}
	e.refused(t, add(), "chat_approve off")
	setPolicy(t, e.pool, e.policy, "chat_approve = true")
	require.NoError(t, add())
	assert.Equal(t, access.StatusApproved, status(t, e.pool, e.a.ID))
}
