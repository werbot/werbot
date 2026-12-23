package app

import (
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/system"
)

// TestSnapshotEmptyForInactiveOrg: the gateways of an organization that is not
// active get no policy, resource, member or key, so they let nobody in and end the
// sessions; the grants stay, by which the modules end theirs; another organization's
// snapshot stays as it was, and the resumption brings the same snapshot back.
func TestSnapshotEmptyForInactiveOrg(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctxA, a, ownerA := s.org(t, "owner")
	ctxB, b, ownerB := s.org(t, "owner")
	gwA, _ := s.gatewayPool(ctxA, t, ownerA)
	gwB, _ := s.gatewayPool(ctxB, t, ownerB)
	require.NoError(t, s.d.Policy.ReplaceBlocklist(ctxA, "test", []netip.Prefix{netip.MustParsePrefix("9.9.9.0/24")}))
	_, err := s.sys.Exec(t.Context(), "UPDATE org_setting SET lock_mode = 'strict', mask_output = 'all' WHERE org_id = $1", a)
	require.NoError(t, err)
	s.d.Licenses = system.NewLicenses(system.LicenseConfig{Pool: s.pool, Keys: testLicenseKeys})
	withLicenseHost(t, s)
	storeLicense(t, s.pool, []string{"saml"}, time.Now().AddDate(1, 0, 0))
	require.NoError(t, s.d.Licenses.Load(t.Context()))
	snapshots := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots
	build := func(org, gw uuid.UUID) *gatewayv1.Snapshot {
		t.Helper()
		snap, err := buildSnapshot(t.Context(), snapshots, org, gw)
		require.NoError(t, err)
		return snap
	}
	setState := func(state string) {
		t.Helper()
		_, err := s.sys.Exec(t.Context(), "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() END WHERE id = $1", a, state)
		require.NoError(t, err)
	}
	fullA, fullB := build(a, gwA), build(b, gwB)
	require.Len(t, fullA.GetResources(), 3)
	require.NotEmpty(t, fullA.GetCedarPolicies())
	require.Contains(t, fullA.GetLicense().GetGrants(), "saml")

	for _, state := range []string{"suspended", "pending_deletion"} {
		active, err := snapshots.Org(t.Context(), a) // read just before the change
		require.NoError(t, err)
		setState(state)
		empty := &gatewayv1.Snapshot{LockMode: "strict", MaskOutput: "all", License: fullA.GetLicense()}
		assert.Equal(t, marshalSnapshot(t, empty), marshalSnapshot(t, build(a, gwA)), state)
		late, err := snapshots.Pool(t.Context(), active, a, gwA)
		require.NoError(t, err)
		assert.Empty(t, late.GetResources(), "%s: the change commits between the organization's part and the pool's", state)
		assert.Equal(t, marshalSnapshot(t, fullB), marshalSnapshot(t, build(b, gwB)), "organization B")
		setState("active")
		assert.Equal(t, marshalSnapshot(t, fullA), marshalSnapshot(t, build(a, gwA)), "active again")
	}
}
