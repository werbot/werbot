package access_test

import (
	"encoding/json"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// getRequest is GetRequest of id as user through the handler.
func getRequest(t *testing.T, h *access.RequestHandler, f dbtest.Fixture, user uuid.UUID, id string) *werbotv1.AccessRequest {
	t.Helper()
	res, err := h.GetRequest(as(f, user), connect.NewRequest(&werbotv1.GetRequestRequest{Id: id}))
	require.NoError(t, err)
	return res.Msg.GetRequest()
}

// TestAccessRequestVotesRPC: GetRequest and ListRequests answer the votes,
// the current step, its deadline and the rule to whom sees the request;
// whoever does not see it gets neither the request nor its votes.
func TestAccessRequestVotesRPC(t *testing.T) {
	t.Run("core rule", func(t *testing.T) {
		e := newRuleEnv(t)
		setPolicy(t, e.pool, e.policy, "rule = NULL")
		outsider := dbtest.User(t, e.pool, e.f.OrgID, principal.RoleMember)
		h := access.NewAccessRequestHandler(e.svc)
		a := e.pending(t)
		before := getRequest(t, h, e.f, e.f.MemberID, a.ID.String())
		assert.Empty(t, before.GetVotes(), "no vote yet")

		res, err := h.Approve(as(e.f, e.f.AdminID), connect.NewRequest(&werbotv1.ApproveRequest{Id: a.ID.String(), Comment: "ok"}))
		require.NoError(t, err)
		assert.Empty(t, res.Msg.GetRequest().GetVotes(), "Approve answers without votes")
		for _, viewer := range []uuid.UUID{e.f.MemberID, e.f.AdminID, e.f.OwnerID} {
			got := getRequest(t, h, e.f, viewer, a.ID.String())
			require.Len(t, got.GetVotes(), 1, "viewer %s", viewer)
			v := got.GetVotes()[0]
			assert.Equal(t, e.f.AdminID.String(), v.GetUserId())
			assert.Equal(t, loginOf(t, e.pool, e.f.AdminID), v.GetUserLogin())
			assert.Equal(t, []any{int32(0), sdk.VoteApprove, sdk.ViaUI, "ok"}, []any{v.GetStep(), v.GetDecision(), v.GetVia(), v.GetComment()})
			assert.NotNil(t, v.GetCreatedAt())
			assert.Zero(t, got.GetStep())
			assert.Nil(t, got.GetStepDeadline())
			assert.Empty(t, got.GetRule())
		}
		mine, err := h.ListRequests(as(e.f, e.f.MemberID), connect.NewRequest(&werbotv1.ListRequestsRequest{}))
		require.NoError(t, err)
		require.Len(t, mine.Msg.GetRequests(), 1)
		assert.Len(t, mine.Msg.GetRequests()[0].GetVotes(), 1, "listing carries the votes too")

		_, err = h.GetRequest(as(e.f, outsider), connect.NewRequest(&werbotv1.GetRequestRequest{Id: a.ID.String()}))
		assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err), "an outsider sees neither the request nor its votes")
		theirs, err := h.ListRequests(as(e.f, outsider), connect.NewRequest(&werbotv1.ListRequestsRequest{}))
		require.NoError(t, err)
		assert.Empty(t, theirs.Msg.GetRequests())
	})

	t.Run("module rule", func(t *testing.T) {
		e := newRuleEnv(t)
		deadline := time.Now().Add(time.Hour).Truncate(time.Second)
		e.rule.set(func(r *testRule) {
			r.evaluate = func(_ sdk.Approval, _ json.RawMessage, votes []sdk.Vote) (sdk.Evaluation, error) {
				return sdk.Evaluation{Status: sdk.ApprovalPending, Step: len(votes), StepDeadline: deadline.Add(time.Duration(len(votes)) * time.Minute),
					Notify: []uuid.UUID{e.f.AdminID, e.f.OwnerID}}, nil
			}
		})
		h := access.NewAccessRequestHandler(e.svc)
		a := e.pending(t)
		got := getRequest(t, h, e.f, e.f.MemberID, a.ID.String())
		assert.Equal(t, "fake", got.GetRule())
		assert.Zero(t, got.GetStep())
		assert.True(t, deadline.Equal(got.GetStepDeadline().AsTime()), "step 0 deadline")

		res, err := h.Approve(as(e.f, e.f.AdminID), connect.NewRequest(&werbotv1.ApproveRequest{Id: a.ID.String()}))
		require.NoError(t, err)
		assert.Empty(t, res.Msg.GetRequest().GetVotes(), "Approve answers without votes")
		got = getRequest(t, h, e.f, e.f.MemberID, a.ID.String())
		assert.Equal(t, "pending", got.GetStatus())
		assert.Equal(t, int32(1), got.GetStep())
		assert.True(t, deadline.Add(time.Minute).Equal(got.GetStepDeadline().AsTime()), "step 1 deadline")
		require.Len(t, got.GetVotes(), 1)
		assert.Equal(t, int32(0), got.GetVotes()[0].GetStep(), "the vote keeps the step it was cast on")

		_, err = h.Approve(as(e.f, e.f.OwnerID), connect.NewRequest(&werbotv1.ApproveRequest{Id: a.ID.String()}))
		require.NoError(t, err)
		got = getRequest(t, h, e.f, e.f.MemberID, a.ID.String())
		assert.Equal(t, int32(2), got.GetStep())
		require.Len(t, got.GetVotes(), 2, "every vote, oldest first")
		for i, want := range []uuid.UUID{e.f.AdminID, e.f.OwnerID} {
			assert.Equal(t, want.String(), got.GetVotes()[i].GetUserId())
			assert.Equal(t, int32(i), got.GetVotes()[i].GetStep())
		}
	})
}
