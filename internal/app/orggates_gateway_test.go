package app

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/license"
	"github.com/werbot/werbot/internal/system"
	"github.com/werbot/werbot/sdk"
)

// TestGatewayAndStorageHooksFollowOrgPlan: the snapshot, its module parts, the
// module calls and the session requirements of a gateway follow the plan of
// the organization of its pool, not that of another one on the same server.
func TestGatewayAndStorageHooksFollowOrgPlan(t *testing.T) {
	r := startGateRig(t)
	t.Run("snapshot_grants", func(t *testing.T) {
		assert.True(t, proto.Equal(&gatewayv1.LicenseGrants{Grants: gateGrants}, r.a.last().GetLicense()), "A: %v", r.a.last().GetLicense())
		assert.True(t, proto.Equal(&gatewayv1.LicenseGrants{Grants: samlGrants}, r.b.last().GetLicense()), "B: %v", r.b.last().GetLicense())
	})
	t.Run("snapshot_part", func(t *testing.T) {
		assert.Equal(t, "part of "+r.a.org.String(), string(r.a.last().GetModuleParts()["gate"]), "positive control")
		assert.Empty(t, r.b.last().GetModuleParts())
		assert.Empty(t, r.b.last().GetFailedParts())
		assert.Zero(t, r.mod.count(r.mod.built, r.b.org), "not built for B")
	})
	t.Run("module_call", func(t *testing.T) {
		require.NoError(t, r.a.call(t), "positive control")
		require.Equal(t, 1, r.mod.count(r.mod.called, r.a.org))
		err := r.b.call(t)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
		assert.ErrorContains(t, err, "feature not licensed")
		assert.Zero(t, r.mod.count(r.mod.called, r.b.org), "fn not called for B")
	})
	t.Run("requirement", func(t *testing.T) {
		res, err := r.a.startSession(t)
		require.NoError(t, err, "positive control: the instance of A runs the module")
		assert.Equal(t, []string{"gate"}, res.GetRequiredModules())
		assert.Equal(t, 1, r.mod.count(r.mod.asked, r.a.org))
		res, err = r.b.startSession(t)
		require.NoError(t, err, "the session of B needs no module")
		assert.Empty(t, res.GetRequiredModules())
		assert.Zero(t, r.mod.count(r.mod.asked, r.b.org), "not asked for B")

		r.change(t, r.b.org, gatePlan)
		r.b.waitGrants(t, gateGrants, true, "the new plan of B")
		_, err = r.b.startSession(t)
		assert.ErrorContains(t, err, "required module not available in pool", "the instance of B does not run the module")
	})
}

// TestSnapshotResentOnPlanChange: a plan change reaches a connected gateway
// on its open stream within planReach; the other organization gets nothing.
// After a lost notification the reconnect of LISTEN does the same: the plans
// are forgotten before the snapshots are built again.
func TestSnapshotResentOnPlanChange(t *testing.T) {
	r := startGateRig(t)
	ofA, before := r.a.last(), r.b.last()

	r.change(t, r.b.org, gatePlan)
	after := r.b.waitGrants(t, gateGrants, true, "B gets the function")
	assert.NotEqual(t, before.GetVersion(), after.GetVersion())
	require.NoError(t, r.b.call(t))
	r.change(t, r.b.org, sdk.Plan{Features: gatePlan.Features, State: sdk.PlanFrozen})
	r.b.waitGrants(t, map[string]*gatewayv1.Grant{"dynamic_db_users": {Enforce: true}}, true, "a frozen plan")
	r.change(t, r.b.org, sdk.Plan{})
	r.b.waitGrants(t, nil, false, "B loses the function")
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(r.b.call(t)))
	assert.Equal(t, ofA.GetVersion(), r.a.last().GetVersion(), "nothing changed for A")

	// A lost notification: the snapshots built meanwhile carry the old plans.
	r.src.set(r.a.org, samlPlan)
	r.src.set(r.b.org, gatePlan)
	for _, e := range []*edge{r.a, r.b} {
		member := dbtest.User(t, r.pool, e.org, "member")
		require.Eventually(t, func() bool { return hasMember(e.last(), member) }, planReach, 20*time.Millisecond)
	}
	r.a.waitGrants(t, gateGrants, true, "positive control: the old plan of A")
	r.b.waitGrants(t, nil, false, "positive control: the old plan of B")
	_, err := dbtest.LoginPool(t, r.pool).Exec(t.Context(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity
		WHERE datname = current_database() AND query LIKE 'LISTEN %'`)
	require.NoError(t, err)
	r.a.waitGrants(t, samlGrants, false, "A after the reconnect")
	r.b.waitGrants(t, gateGrants, true, "B after the reconnect")
}

// TestSnapshotResentAfterSourceFailure: plans change while their source is
// down, so the gateways get snapshots with the old grants. Once the source
// answers again, the next question about each organization brings its gateway
// the new grants on the open stream: a function taken away and one given.
func TestSnapshotResentAfterSourceFailure(t *testing.T) {
	r := startGateRig(t)
	r.src.down.Store(true)
	r.change(t, r.a.org, samlPlan)
	r.change(t, r.b.org, gatePlan)
	for _, e := range []*edge{r.a, r.b} { // a snapshot built after the change
		require.Eventually(t, func() bool { return r.src.failed(e.org) > 0 }, planReach, 20*time.Millisecond)
		member := dbtest.User(t, r.pool, e.org, "member")
		require.Eventually(t, func() bool { return hasMember(e.last(), member) }, planReach, 20*time.Millisecond)
	}
	r.a.waitGrants(t, gateGrants, true, "positive control: the old plan of A")
	r.b.waitGrants(t, samlGrants, false, "positive control: the old plan of B")
	require.NoError(t, r.a.call(t), "the server goes by the old plan too")

	r.src.down.Store(false)
	require.Eventually(t, func() bool {
		return connect.CodeOf(r.a.call(t)) == connect.CodePermissionDenied && r.b.call(t) == nil
	}, 2*planReach, 100*time.Millisecond, "the server asks the source again")
	r.a.waitGrants(t, samlGrants, false, "taken away from A")
	r.b.waitGrants(t, gateGrants, true, "given to B")
}

// TestSnapshotUnchangedSelfHosted: without a source of plans every
// organization gets each feature of the license that the server knows, as the
// license grants it.
func TestSnapshotUnchangedSelfHosted(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	now := time.Now()
	s.d.Licenses = system.NewLicenses(system.LicenseConfig{Pool: s.pool, Keys: testLicenseKeys, Now: func() time.Time { return now }})
	legacy := sdk.Module{Name: "old", Feature: "ee", Init: func(context.Context, sdk.Host) error { return nil }} //nolint:staticcheck // the deprecated field under test
	withLicenseHost(t, s, legacy)
	snaps := tunnelSnapshots{s: s.d, logger: slog.New(slog.DiscardHandler)}
	features := []string{"ee"}
	for _, f := range sdk.Features() {
		features = append(features, string(f))
	}
	ctx, a, _ := s.org(t, "owner")
	_, b, _ := s.org(t, "owner")
	want := func(msg string, licensed []string, g *gatewayv1.Grant) {
		t.Helper()
		require.NoError(t, s.d.Licenses.Load(ctx))
		var lic *gatewayv1.LicenseGrants
		if len(licensed) > 0 {
			lic = &gatewayv1.LicenseGrants{Grants: map[string]*gatewayv1.Grant{}}
		}
		for _, f := range licensed {
			lic.Grants[f] = g
		}
		for _, org := range []uuid.UUID{a, b} {
			snap, err := snaps.Org(ctx, org)
			require.NoError(t, err)
			assert.True(t, proto.Equal(&gatewayv1.Snapshot{License: lic}, &gatewayv1.Snapshot{License: snap.GetLicense()}), "%s: %v", msg, snap.GetLicense())
		}
	}

	want("no license", nil, nil)
	storeLicense(t, s.pool, features, now.AddDate(1, 0, 0))
	want("every feature", features, gateFull)
	now = now.AddDate(1, 0, 15) // after the grace period
	want("expired", features, &gatewayv1.Grant{Enforce: true})
	storeLicense(t, s.pool, features[:2], now.AddDate(1, 0, 0))
	want("some features", features[:2], gateFull)

	// Two accepted differences from a snapshot made of the bare license, both
	// without an effect: no module can use a key its server does not know, and
	// a gateway reads an absent license part like an empty one.
	storeLicense(t, s.pool, append([]string{"future_feature"}, features[:2]...), now.AddDate(1, 0, 0))
	want("a key this server does not know is left out", features[:2], gateFull)
	storeLicense(t, s.pool, nil, now.AddDate(1, 0, 0))
	want("a license without features: no license part", nil, nil)
	require.Equal(t, license.StatusValid, s.d.Licenses.Current().Status, "positive control: the license is there")
}
