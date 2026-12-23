package inventory_test

import (
	"context"
	"encoding/hex"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// MCPToolService is for owners and admins; ids are checked; ListPins
// carries every field with the hash in hex; ApprovePin needs the shown hash.
func TestMCPToolServiceRPC(t *testing.T) {
	e := pinSetup(t)
	h := inventory.NewMCPToolHandler(e.svc, func(context.Context, uuid.UUID) bool { return false })
	shown := tool("search", "1", true)
	e.report(t, shown)
	res := e.res.ID.String()
	hash := hex.EncodeToString(shown.Hash)

	member := dbtest.User(t, e.pool, e.org, "member")
	mctx := principal.With(context.Background(), principal.Principal{UserID: member, OrgID: e.org, Role: "member"})
	_, err := h.ListPins(mctx, connect.NewRequest(&werbotv1.ListPinsRequest{ResourceId: res}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = h.ApprovePin(mctx, connect.NewRequest(&werbotv1.ApprovePinRequest{ResourceId: res, Tool: "search", Hash: hash}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, err = h.BlockPin(mctx, connect.NewRequest(&werbotv1.BlockPinRequest{ResourceId: res, Tool: "search"}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))

	_, err = h.ListPins(e.ctx, connect.NewRequest(&werbotv1.ListPinsRequest{ResourceId: "x"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = h.ApprovePin(e.ctx, connect.NewRequest(&werbotv1.ApprovePinRequest{ResourceId: "x", Tool: "search", Hash: hash}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = h.BlockPin(e.ctx, connect.NewRequest(&werbotv1.BlockPinRequest{ResourceId: "x", Tool: "search"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	_, err = h.ApprovePin(e.ctx, connect.NewRequest(&werbotv1.ApprovePinRequest{ResourceId: res, Tool: "search", Hash: "zz"}))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))

	list, err := h.ListPins(e.ctx, connect.NewRequest(&werbotv1.ListPinsRequest{ResourceId: res}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetPins(), 1)
	p := list.Msg.GetPins()[0]
	assert.Equal(t, "search", p.GetTool())
	assert.Equal(t, "approved", p.GetStatus())
	assert.Equal(t, "desc 1", p.GetDescription())
	assert.JSONEq(t, string(shown.InputSchema), p.GetInputSchemaJson())
	assert.Equal(t, hash, p.GetHash())
	assert.True(t, p.GetReadOnlyHint())
	assert.NotNil(t, p.GetFirstSeenAt())
	assert.Nil(t, p.GetChangedAt())
	assert.Nil(t, p.GetDecidedAt())
	assert.Empty(t, p.GetDecidedBy())

	blocked, err := h.BlockPin(e.ctx, connect.NewRequest(&werbotv1.BlockPinRequest{ResourceId: res, Tool: "search"}))
	require.NoError(t, err)
	assert.Equal(t, "blocked", blocked.Msg.GetPin().GetStatus())
	assert.Equal(t, e.owner.String(), blocked.Msg.GetPin().GetDecidedBy())
	assert.NotNil(t, blocked.Msg.GetPin().GetDecidedAt())

	e.report(t, tool("search", "2", true))
	_, err = h.ApprovePin(e.ctx, connect.NewRequest(&werbotv1.ApprovePinRequest{ResourceId: res, Tool: "search", Hash: hash}))
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
	assert.ErrorContains(t, err, "tool changed since it was shown")
	_, err = h.BlockPin(e.ctx, connect.NewRequest(&werbotv1.BlockPinRequest{ResourceId: res, Tool: "other"}))
	assert.Equal(t, connect.CodeNotFound, connect.CodeOf(err))

	next := hex.EncodeToString(tool("search", "2", true).Hash)
	approved, err := h.ApprovePin(e.ctx, connect.NewRequest(&werbotv1.ApprovePinRequest{ResourceId: res, Tool: "search", Hash: next}))
	require.NoError(t, err)
	assert.Equal(t, "approved", approved.Msg.GetPin().GetStatus())
	assert.Equal(t, next, approved.Msg.GetPin().GetHash())
	assert.NotNil(t, approved.Msg.GetPin().GetChangedAt())
}
