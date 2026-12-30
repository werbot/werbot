package app

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	hostmodules "github.com/werbot/werbot/internal/modules"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// switchPart is the snapshot part of the module "parts": the bytes it holds,
// or an error while fail is set.
type switchPart struct {
	data atomic.Pointer[[]byte]
	fail atomic.Bool
}

func (p *switchPart) Name() string { return "parts" }

func (p *switchPart) Build(context.Context, pgx.Tx, uuid.UUID, uuid.UUID) ([]byte, error) {
	if p.fail.Load() {
		return nil, errors.New("part bug")
	}
	return *p.data.Load(), nil
}

func (p *switchPart) set(b string) { v := []byte(b); p.data.Store(&v) }

// The modules parts and partswatch are registered for every test of this
// package: with dynamic_db_users licensed parts builds partsPart into the
// snapshots; a gateway's InitGateway keeps the host of parts in partsGateway
// and counts the snapshots that reach the callbacks of parts in partsSeen
// and of partswatch (no part, so never skipped) in watchSeen.
var (
	partsPart            = &switchPart{}
	partsGateway         atomic.Pointer[sdk.GatewayHost]
	partsSeen, watchSeen atomic.Int64
)

func init() {
	partsPart.set("v1")
	sdk.Register(sdk.Module{Name: "parts", Features: []sdk.Feature{sdk.FeatureDynamicDBUsers},
		Init: func(_ context.Context, h sdk.Host) error { h.AddSnapshotPart(partsPart); return nil },
		InitGateway: func(_ context.Context, h sdk.GatewayHost) error {
			partsGateway.Store(&h)
			h.OnSnapshot(func(context.Context) error { partsSeen.Add(1); return nil })
			return nil
		}})
	sdk.Register(sdk.Module{Name: "partswatch", Init: func(context.Context, sdk.Host) error { return nil },
		InitGateway: func(_ context.Context, h sdk.GatewayHost) error {
			h.OnSnapshot(func(context.Context) error { watchSeen.Add(1); return nil })
			return nil
		}})
}

// TestPartFailureKeepsCoreSnapshot: the licensed part reaches the embedded
// gateway; while it fails, the snapshots still reach it (a member change
// among them), the gateway keeps the previous part and skips the module's
// callbacks.
func TestPartFailureKeepsCoreSnapshot(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	partsGateway.Store(nil)
	t.Cleanup(func() { partsPart.fail.Store(false) })
	r := startLicensed(t, dbURL, "--with-gateway")
	hc := ownerOf(t, r.api)
	localPool(t, werbotv1connect.NewGatewayServiceClient(hc, r.api), 1, 30*time.Second)
	gh := partsGateway.Load()
	require.NotNil(t, gh, "the embedded gateway runs InitGateway")
	part := func() string { return string((*gh).SnapshotPart("parts")) }
	assert.Empty(t, part(), "not licensed: no part")

	_, err := werbotv1connect.NewLicenseServiceClient(hc, r.api).SetLicense(context.Background(), connect.NewRequest(&werbotv1.SetLicenseRequest{
		Token: signLicense(t, pool, []string{string(sdk.FeatureDynamicDBUsers)}, time.Now().AddDate(1, 0, 0))}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return part() == "v1" }, licenseWait, 50*time.Millisecond, "positive control: the part arrives")

	var org uuid.UUID
	require.NoError(t, sys.QueryRow(context.Background(), "SELECT id FROM organization").Scan(&org))
	partsPart.fail.Store(true)
	seen, watched := partsSeen.Load(), watchSeen.Load()
	// The failed part reaches the gateway first, so the next snapshot differs
	// from it only by the member change: a refresh still pending from the
	// license change may build before the member insert commits and would
	// otherwise count as its snapshot.
	_, err = sys.Exec(context.Background(), "SELECT pg_notify('werbot_org_changed', $1::text)", org)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return watchSeen.Load() > watched }, licenseWait, 50*time.Millisecond,
		"the snapshot without the part arrives")
	watched = watchSeen.Load()
	member := dbtest.User(t, pool, org, "member") // a core change while the part fails
	require.Eventually(t, func() bool { return watchSeen.Load() > watched }, licenseWait, 50*time.Millisecond,
		"the snapshot still arrives")
	watched = watchSeen.Load()
	_, err = sys.Exec(context.Background(), "DELETE FROM membership WHERE user_id = $1", member)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return watchSeen.Load() > watched }, licenseWait, 50*time.Millisecond,
		"the member removal reaches the gateway while the part fails")
	assert.Equal(t, seen, partsSeen.Load(), "no callback of the failed module")
	assert.Equal(t, "v1", part(), "the gateway keeps the previous part")
}

// withPart gives the services of s the module host of an OSS module with p.
func withPart(t *testing.T, s stage4, p sdk.SnapshotPart) {
	t.Helper()
	h := hostmodules.New(hostmodules.Config{Pool: s.pool, Metrics: metrics.NewRegistry(), Logger: slog.New(slog.DiscardHandler),
		Mutating: map[string]bool{}, Grant: func(string) (bool, bool) { return false, false },
		Subscribe: func(string, string, func(context.Context, string)) {}},
		[]sdk.Module{{Name: "parts", Init: func(_ context.Context, h sdk.Host) error { h.AddSnapshotPart(p); return nil }}})
	require.NoError(t, h.Init(t.Context(), http.NewServeMux(), nil))
	s.d.modules = h
}

func hasMember(snap *gatewayv1.Snapshot, user uuid.UUID) bool {
	return slices.ContainsFunc(snap.GetMembers(), func(m *gatewayv1.Member) bool { return m.GetUserId() == user.String() })
}

// TestPoolSnapshotParts: a failing part leaves the pool snapshot built (so
// it is sent) without the part and with its name in failed_parts, and a
// member removal still changes it.
func TestPoolSnapshotParts(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, owner := s.org(t, "owner")
	gw, _ := s.gatewayPool(ctx, t, owner)
	p := &switchPart{}
	p.set("v1")
	withPart(t, s, p)
	snaps := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots
	member := dbtest.User(t, s.pool, org, "member")

	ok, err := buildSnapshot(ctx, snaps, org, gw)
	require.NoError(t, err)
	assert.Equal(t, map[string][]byte{"parts": []byte("v1")}, ok.GetModuleParts(), "positive control")
	assert.Empty(t, ok.GetFailedParts())
	assert.True(t, hasMember(ok, member))

	p.fail.Store(true)
	failed, err := buildSnapshot(ctx, snaps, org, gw)
	require.NoError(t, err, "a failed part does not stop the snapshot")
	assert.Empty(t, failed.GetModuleParts())
	assert.Equal(t, []string{"parts"}, failed.GetFailedParts())
	assert.Len(t, failed.GetResources(), 3, "the core part is complete")

	_, err = s.sys.Exec(ctx, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", org, member)
	require.NoError(t, err)
	removed, err := buildSnapshot(ctx, snaps, org, gw)
	require.NoError(t, err)
	assert.False(t, hasMember(removed, member), "the removal reaches the gateway while the part fails")
	assert.Equal(t, []string{"parts"}, removed.GetFailedParts())
}

// TestSnapshotVersionCoversParts: the version hashes the deterministic
// encoding, which covers the parts and ignores their map order.
func TestSnapshotVersionCoversParts(t *testing.T) {
	s := newStage4(t, slog.New(slog.DiscardHandler))
	ctx, org, owner := s.org(t, "owner")
	gw, _ := s.gatewayPool(ctx, t, owner)
	p := &switchPart{}
	p.set("v1")
	withPart(t, s, p)
	snaps := newTunnelDeps(s.d, metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Snapshots
	build := func() []byte {
		snap, err := buildSnapshot(ctx, snaps, org, gw)
		require.NoError(t, err)
		return marshalSnapshot(t, snap)
	}

	first := build()
	assert.Equal(t, first, build(), "the same data, the same version")
	p.set("v2")
	assert.NotEqual(t, first, build(), "another part, another version")

	ab, ba := &gatewayv1.Snapshot{ModuleParts: map[string][]byte{}}, &gatewayv1.Snapshot{ModuleParts: map[string][]byte{}}
	ab.ModuleParts["a"], ab.ModuleParts["b"] = []byte("1"), []byte("2")
	ba.ModuleParts["b"], ba.ModuleParts["a"] = []byte("2"), []byte("1")
	assert.Equal(t, marshalSnapshot(t, ab), marshalSnapshot(t, ba))
}

// TestOnSnapshotNeedsGrant: the snapshot callbacks of a module run only
// while the snapshot's license enforces its feature; an OSS module's always.
func TestOnSnapshotNeedsGrant(t *testing.T) {
	pool, dbURL := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	partsGateway.Store(nil)
	r := startLicensed(t, dbURL, "--with-gateway")
	hc := ownerOf(t, r.api)
	localPool(t, werbotv1connect.NewGatewayServiceClient(hc, r.api), 1, 30*time.Second)
	gh := partsGateway.Load()
	require.NotNil(t, gh)
	var org uuid.UUID
	require.NoError(t, sys.QueryRow(context.Background(), "SELECT id FROM organization").Scan(&org))
	// change sends a new snapshot and waits until the OSS module saw it.
	change := func(msg string) {
		watched := watchSeen.Load()
		dbtest.User(t, pool, org, "member")
		require.Eventually(t, func() bool { return watchSeen.Load() > watched }, licenseWait, 50*time.Millisecond, msg)
	}

	seen := partsSeen.Load()
	change("positive control: the OSS module's callback runs")
	assert.Equal(t, seen, partsSeen.Load(), "no license: no callback of the gated module")

	lic := werbotv1connect.NewLicenseServiceClient(hc, r.api)
	_, err := lic.SetLicense(context.Background(), connect.NewRequest(&werbotv1.SetLicenseRequest{
		Token: signLicense(t, pool, []string{string(sdk.FeatureDynamicDBUsers)}, time.Now().AddDate(1, 0, 0))}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return partsSeen.Load() > seen }, licenseWait, 50*time.Millisecond, "licensed: the callback runs")

	_, err = lic.DeleteLicense(context.Background(), connect.NewRequest(&werbotv1.DeleteLicenseRequest{}))
	require.NoError(t, err)
	require.Eventually(t, func() bool { return (*gh).License(sdk.FeatureDynamicDBUsers) == sdk.Grant{} }, licenseWait, 50*time.Millisecond)
	seen = partsSeen.Load()
	change("a snapshot after the license is gone")
	assert.Equal(t, seen, partsSeen.Load(), "a module that lost its grant gets no further callback")
}
