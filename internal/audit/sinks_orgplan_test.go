package audit_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// grantOf grants *g to every organization.
func grantOf(g *sdk.Grant) export.GrantFunc {
	return func(context.Context, uuid.UUID, sdk.Feature) sdk.Grant { return *g }
}

// TestSinksFollowOrgGrant: a module sink of an organization follows the grant
// of that organization: B without the function can list and delete its sink and
// nothing else, A keeps all of it. The grant is asked while no connection of
// the pool is in use.
func TestSinksFollowOrgGrant(t *testing.T) {
	e := newKindEnv(t)
	ctx, a, b := t.Context(), e.admin(), e.b.Principal(e.b.AdminID)
	grants := map[uuid.UUID]sdk.Grant{a.OrgID: *e.grant, b.OrgID: *e.grant}
	var inUse int32 // the most connections in use when a grant was asked
	asked := map[uuid.UUID]int{}
	kinds := export.NewRegistry(append(export.CoreKinds(), e.fake.kind("fake_siem", "ocsf", "native"))...)
	sinks := audit.NewSinks(e.pool, e.keys, audit.Formats("test"), kinds, func(_ context.Context, orgID uuid.UUID, _ sdk.Feature) sdk.Grant {
		inUse = max(inUse, e.pool.Stat().AcquiredConns())
		asked[orgID]++
		return grants[orgID]
	})
	mod := moduleSink("siem", `{"url": "https://siem.example.test"}`)
	inA, _, err := sinks.Create(ctx, a, mod, "")
	require.NoError(t, err)
	inB, _, err := sinks.Create(ctx, b, mod, "")
	require.NoError(t, err, "positive control: B has the function")
	stored := e.row(t, inB.ID)

	grants[b.OrgID] = sdk.Grant{}
	other := moduleSink("other", `{}`)
	_, _, err = sinks.Create(ctx, b, other, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "Create")
	_, err = sinks.Update(ctx, b, inB, "")
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "Update")
	_, err = sinks.Reset(ctx, b, inB.ID, time.Now().Add(-time.Hour))
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "Reset")
	_, err = sinks.Test(ctx, b, inB.ID)
	require.ErrorIs(t, err, apperr.ErrPermissionDenied, "Test")
	assert.Empty(t, e.fake.delivered)
	assert.Equal(t, stored, e.row(t, inB.ID), "refusals change nothing")
	list, err := sinks.List(ctx, b)
	require.NoError(t, err)
	assert.Len(t, list, 1)

	_, err = sinks.Update(ctx, a, inA, "")
	require.NoError(t, err, "A: Update")
	_, err = sinks.Reset(ctx, a, inA.ID, time.Now())
	require.NoError(t, err, "A: Reset")
	text, err := sinks.Test(ctx, a, inA.ID)
	require.NoError(t, err, "A: Test")
	assert.Empty(t, text)
	assert.Len(t, e.fake.delivered, 1)

	require.NoError(t, sinks.Delete(ctx, b, inB.ID), "B may delete")
	assert.Positive(t, asked[a.OrgID])
	assert.Positive(t, asked[b.OrgID])
	assert.Zero(t, inUse, "no transaction is open while the plan may be loaded")
}

// TestSinkAsksPlanOfItsKind: creating and testing a core sink asks for no plan
// while module kinds are registered; a module sink asks once per call, for the
// organization of the call.
func TestSinkAsksPlanOfItsKind(t *testing.T) {
	e := newKindEnv(t)
	ctx, b := t.Context(), e.b.Principal(e.b.AdminID)
	var asked []uuid.UUID
	kinds := export.NewRegistry(append(export.CoreKinds(), e.fake.kind("fake_siem", "ocsf"), e.fake.kind("qradar", "leef"))...)
	sinks := audit.NewSinks(e.pool, e.keys, audit.Formats("test"), kinds, func(_ context.Context, orgID uuid.UUID, _ sdk.Feature) sdk.Grant {
		asked = append(asked, orgID)
		return *e.grant
	})
	r := newReceiver(t)
	use := func(in audit.Sink, calls ...uuid.UUID) {
		t.Helper()
		asked = nil
		s, _, err := sinks.Create(ctx, b, in, "")
		require.NoError(t, err)
		assert.Equal(t, calls, asked, "Create of %s", in.Kind)
		asked = nil
		text, err := sinks.Test(ctx, b, s.ID)
		require.NoError(t, err)
		assert.Empty(t, text)
		assert.Equal(t, calls, asked, "Test of %s", in.Kind)
	}
	use(webhook("hook", r.srv.URL))
	assert.Len(t, r.deliveries(), 1)
	use(moduleSink("siem", `{}`), b.OrgID)
}
