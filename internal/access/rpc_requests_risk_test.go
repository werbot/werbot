package access_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestAccessRequestRiskRPC: GetRequest and ListRequests carry the risk a
// provider gave at creation; without a provider the field is unset.
func TestAccessRequestRiskRPC(t *testing.T) {
	read := func(t *testing.T, e *ctxEnv) (got, listed *werbotv1.AccessRequest) {
		t.Helper()
		e.policy(t, "prod", access.ModeManual, e.f.ResourceID, "")
		a := e.request(t, e.f.ResourceID)
		h := access.NewAccessRequestHandler(e.svc)
		member := principal.With(context.Background(), e.f.Principal(e.f.MemberID))
		res, err := h.GetRequest(member, connect.NewRequest(&werbotv1.GetRequestRequest{Id: a.ID.String()}))
		require.NoError(t, err)
		owner := principal.With(context.Background(), e.f.Principal(e.f.OwnerID))
		list, err := h.ListRequests(owner, connect.NewRequest(&werbotv1.ListRequestsRequest{Scope: werbotv1.RequestScope_REQUEST_SCOPE_TO_APPROVE}))
		require.NoError(t, err)
		require.Len(t, list.Msg.GetRequests(), 1)
		return res.Msg.GetRequest(), list.Msg.GetRequests()[0]
	}

	got, listed := read(t, newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 42}}))
	assert.Equal(t, int32(42), got.GetRisk(), "GetRequest")
	assert.Equal(t, int32(42), listed.GetRisk(), "ListRequests to_approve")

	got, listed = read(t, newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 0}}))
	require.NotNil(t, got.Risk, "risk 0 is set, not missing")
	assert.Equal(t, int32(0), got.GetRisk())
	require.NotNil(t, listed.Risk)
	assert.Equal(t, int32(0), listed.GetRisk())

	got, listed = read(t, newCtxEnv(t))
	assert.Nil(t, got.Risk, "no provider: unset, not 0")
	assert.Nil(t, listed.Risk)
}
