package inventory_test

import (
	"context"
	"encoding/hex"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/inventory"
	"github.com/werbot/werbot/internal/inventory/dbq"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// frozenPins is a pinEnv behind the handler; the plan of the organizations in
// frozen is frozen.
type frozenPins struct {
	pinEnv
	h      *inventory.MCPToolHandler
	frozen map[uuid.UUID]bool
	asked  int // questions about a plan
}

func frozenPinSetup(t *testing.T) *frozenPins {
	t.Helper()
	f := &frozenPins{pinEnv: pinSetup(t), frozen: map[uuid.UUID]bool{}}
	f.h = inventory.NewMCPToolHandler(f.svc, func(_ context.Context, org uuid.UUID) bool { f.asked++; return f.frozen[org] })
	return f
}

// approve approves version v of name.
func (f *frozenPins) approve(name, v string) error {
	_, err := f.h.ApprovePin(f.ctx, connect.NewRequest(&werbotv1.ApprovePinRequest{ResourceId: f.res.ID.String(), Tool: name,
		Hash: hex.EncodeToString(tool(name, v, false).Hash)}))
	return err
}

func (f *frozenPins) block(t *testing.T, name string) {
	t.Helper()
	_, err := f.h.BlockPin(f.ctx, connect.NewRequest(&werbotv1.BlockPinRequest{ResourceId: f.res.ID.String(), Tool: name}))
	require.NoError(t, err)
}

// TestApprovePinFrozen: while the plan is frozen an approval gives back a tool that
// changed and was approved before, and no other. Without a frozen plan each of
// these approvals works.
func TestApprovePinFrozen(t *testing.T) {
	f := frozenPinSetup(t)
	reports := func(name string, versions ...string) {
		for _, v := range versions {
			f.report(t, tool(name, v, false))
		}
	}
	for name, c := range map[string]struct {
		before func(name string) // ends with version 2, or 1 of a tool that never changed
		at     string
		passes bool
	}{
		"changed":                    {func(n string) { reports(n, "1", "2") }, "2", true},
		"changed-twice":              {func(n string) { reports(n, "1", "3", "2") }, "2", true},
		"changed-after-approval":     {func(n string) { reports(n, "1", "3"); require.NoError(t, f.approve(n, "3")); reports(n, "2") }, "2", true},
		"unblocked-then-changed":     {func(n string) { reports(n, "1"); f.block(t, n); require.NoError(t, f.approve(n, "1")); reports(n, "2") }, "2", true},
		"blocked":                    {func(n string) { reports(n, "1"); f.block(t, n) }, "1", false},
		"blocked-then-changed":       {func(n string) { reports(n, "1"); f.block(t, n); reports(n, "2") }, "2", false},
		"blocked-then-changed-twice": {func(n string) { reports(n, "1"); f.block(t, n); reports(n, "3", "2") }, "2", false},
		"changed-then-blocked":       {func(n string) { reports(n, "1", "2"); f.block(t, n) }, "2", false},
		"approved":                   {func(n string) { reports(n, "1") }, "1", false},
	} {
		t.Run(name, func(t *testing.T) {
			clear(f.frozen)
			c.before(name)
			control := name + "-control"
			c.before(control)
			require.NoError(t, f.approve(control, c.at), "control: the plan is not frozen")
			assert.Equal(t, inventory.PinApproved, f.pin(t, control).Status)

			f.frozen[f.org] = true
			before, audited := f.pin(t, name), f.audits(t, "mcp.tool.approve")
			err := f.approve(name, c.at)
			if c.passes {
				require.NoError(t, err)
				assert.Equal(t, inventory.PinApproved, f.pin(t, name).Status)
				assert.Equal(t, audited+1, f.audits(t, "mcp.tool.approve"))
				return
			}
			require.EqualError(t, err, "failed_precondition: organization frozen: failed precondition")
			assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(err))
			assert.Equal(t, before, f.pin(t, name), "nothing changed")
			assert.Equal(t, audited, f.audits(t, "mcp.tool.approve"))
			delete(f.frozen, f.org)
			require.NoError(t, f.approve(name, c.at), "the plan is active again")
		})
	}
}

// TestPinsFrozen: with a frozen plan the pins are read, tools are blocked and an
// approval of a version that nobody saw keeps its answer. Only an approval asks for
// the plan, once, and that of its own organization.
func TestPinsFrozen(t *testing.T) {
	f := frozenPinSetup(t)
	f.frozen[f.org] = true
	f.report(t, tool("search", "1", false))
	f.block(t, "search")
	assert.Equal(t, inventory.PinBlocked, f.pin(t, "search").Status)
	assert.Equal(t, 1, f.audits(t, "mcp.tool.block"))
	_, err := f.h.ListPins(f.ctx, connect.NewRequest(&werbotv1.ListPinsRequest{ResourceId: f.res.ID.String()}))
	require.NoError(t, err)
	member := principal.With(t.Context(), principal.Principal{UserID: f.owner, OrgID: f.org, Role: principal.RoleMember})
	_, err = f.h.ApprovePin(member, connect.NewRequest(&werbotv1.ApprovePinRequest{ResourceId: f.res.ID.String(), Tool: "search",
		Hash: hex.EncodeToString(tool("search", "1", false).Hash)}))
	require.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	assert.Zero(t, f.asked)
	assert.ErrorContains(t, f.approve("search", "2"), "tool changed since it was shown")
	assert.Equal(t, 1, f.asked)

	b := &frozenPins{pinEnv: f.pinEnv, h: f.h}
	b.ctx, b.org = f.otherOrg(t)
	b.edge = b.newPool(t, "edge")
	b.res = b.mcpResource(t, "jira", &b.edge.ID)
	b.report(t, tool("search", "1", false))
	b.block(t, "search")
	require.NoError(t, b.approve("search", "1"), "the plan of B is active")
	assert.ErrorContains(t, f.approve("search", "1"), "organization frozen")
	p, _ := principal.From(f.ctx)
	_, err = f.svc.DecideToolPin(f.ctx, p, f.res.ID, "search", inventory.PinBlocked, nil, true)
	require.NoError(t, err, "the service itself lets a block pass")
}

// TestToolChangeAfterBlock: a tool that an admin blocked and that changed since is
// shown without a decision, like any changed tool, and stays refused with a frozen
// plan when the account of that admin is gone.
func TestToolChangeAfterBlock(t *testing.T) {
	f := frozenPinSetup(t)
	f.report(t, tool("search", "1", false))
	f.block(t, "search")
	require.NotNil(t, f.pin(t, "search").DecidedBy, "control")
	f.report(t, tool("search", "2", false))
	p := f.pin(t, "search")
	assert.Nil(t, p.DecidedBy)
	assert.Nil(t, p.DecidedAt)

	_, err := f.sys.Exec(t.Context(), "UPDATE mcp_tool_pin SET decided_by = NULL WHERE org_id = $1", f.org)
	require.NoError(t, err)
	f.frozen[f.org] = true
	assert.ErrorContains(t, f.approve("search", "2"), "organization frozen")
}

// TestApprovePinFrozenWaits: the decision about a frozen plan is made on the locked
// pin: an approval that comes while an admin blocks the tool waits and is refused.
func TestApprovePinFrozenWaits(t *testing.T) {
	f := frozenPinSetup(t)
	f.report(t, tool("search", "1", false))
	f.report(t, tool("search", "2", false))
	f.frozen[f.org] = true
	blocked, approved := dbtest.InOrder(t, f.sys, func() error {
		_, err := f.h.BlockPin(f.ctx, connect.NewRequest(&werbotv1.BlockPinRequest{ResourceId: f.res.ID.String(), Tool: "search"}))
		return err
	}, func() error { return f.approve("search", "2") }, "SELECT FROM mcp_tool_pin WHERE org_id = $1 FOR UPDATE", f.org)
	require.NoError(t, blocked)
	assert.ErrorContains(t, approved, "organization frozen")
	assert.Equal(t, inventory.PinBlocked, f.pin(t, "search").Status)
}

// TestToolPinTimes: the time of a decision and of a change is that of its write: the
// later one is later also when its transaction began first.
func TestToolPinTimes(t *testing.T) {
	f := frozenPinSetup(t)
	early := func(meanwhile func(), write func(*dbq.Queries) error) {
		t.Helper()
		require.NoError(t, pgx.BeginFunc(t.Context(), f.sys, func(tx pgx.Tx) error {
			_, err := tx.Exec(t.Context(), "SELECT now()")
			require.NoError(t, err)
			meanwhile()
			return write(dbq.New(tx))
		}))
	}
	next := tool("search", "3", false)
	f.report(t, tool("search", "1", false))
	early(func() { f.report(t, tool("search", "2", false)) }, func(q *dbq.Queries) error {
		_, err := q.DecideToolPin(t.Context(), dbq.DecideToolPinParams{ResourceID: f.res.ID, OrgID: f.org, Tool: "search",
			Status: inventory.PinBlocked, DecidedBy: &f.owner})
		return err
	})
	assert.Equal(t, &f.owner, f.pin(t, "search").DecidedBy, "the version shown was blocked by the owner")
	early(func() { f.block(t, "search") }, func(q *dbq.Queries) error {
		return q.BlockChangedToolPin(t.Context(), dbq.BlockChangedToolPinParams{OrgID: f.org, ResourceID: f.res.ID, Tool: "search",
			Hash: next.Hash, Description: next.Description, InputSchema: next.InputSchema})
	})
	assert.Nil(t, f.pin(t, "search").DecidedBy, "nobody decided about the new version")
}
