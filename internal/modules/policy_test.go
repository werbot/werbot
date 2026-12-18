package modules

import (
	"context"
	"fmt"
	"log/slog"
	"net/netip"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	_ "github.com/werbot/werbot/internal/connector/ssh"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/policy"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk"
)

// policySources serve one snapshot: res, binds and no teams.
type policySources struct {
	res   []policy.SnapshotResource
	binds []policy.Binding
}

func (p policySources) PolicyResources(context.Context, uuid.UUID) ([]policy.SnapshotResource, error) {
	return p.res, nil
}
func (p policySources) PolicyBindings(context.Context, uuid.UUID) ([]policy.Binding, error) {
	return p.binds, nil
}
func (policySources) UserTeams(context.Context, uuid.UUID, uuid.UUID) ([]uuid.UUID, error) {
	return nil, nil
}

// policyWorld: the member is bound to the ssh resource of the fixture; pol
// is Host.Policy over the real policy and session services.
type policyWorld struct {
	pool *pgxpool.Pool
	sys  *pgxpool.Pool // werbot_system: test SQL
	f    dbtest.Fixture
	cfg  Config
}

func newPolicyWorld(t testing.TB) policyWorld {
	t.Helper()
	pool, _ := dbtest.New(t)
	f := dbtest.Seed(t, pool)
	src := policySources{res: []policy.SnapshotResource{{ID: f.ResourceID, Name: "web", Type: "ssh"}},
		binds: []policy.Binding{{ID: uuid.New(), SubjectType: "user", SubjectID: f.MemberID, ResourceID: &f.ResourceID}}}
	svc := policy.New(policy.Deps{Pool: pool, Resources: src, Bindings: src, Teams: src, Logger: slog.New(slog.DiscardHandler)})
	return policyWorld{pool: pool, sys: dbtest.SystemPool(t, pool), f: f, cfg: Config{Pool: pool, Policy: svc, History: session.New(pool)}}
}

// policy is Host.Policy of a module on w.
func (w policyWorld) policy(t *testing.T) sdk.Policy {
	t.Helper()
	return keepHost(t, w.cfg, sdk.Module{Name: "t"}).Policy()
}

// forbid is a draft custom policy forbidding everything to user.
func forbid(t testing.TB, user uuid.UUID) sdk.PolicyDraft {
	t.Helper()
	spec, err := protojson.Marshal(&werbotv1.CreateCustomPolicyRequest{Name: "deny", Enabled: true,
		Cedar: fmt.Sprintf(`forbid (principal == Werbot::User::%q, action, resource);`, user)})
	require.NoError(t, err)
	return sdk.PolicyDraft{Kind: sdk.PolicyDraftCustom, ID: uuid.New(), Spec: spec}
}

// startSession inserts a session of user on the fixture resource started at.
func (w policyWorld) startSession(t testing.TB, user uuid.UUID, at time.Time, kind, command string) {
	t.Helper()
	_, err := w.sys.Exec(context.Background(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id,
		client_ip, started_at, kind, command) VALUES ($1, $2, $3, $4, $5, '10.0.0.1', $6, $7, $8)`,
		w.f.OrgID, user, w.f.ResourceID, w.f.GatewayID, w.f.InstanceID, at, kind, command)
	require.NoError(t, err)
}

func TestHostPolicyEvaluate(t *testing.T) {
	w := newPolicyWorld(t)
	pol := w.policy(t)
	q := []sdk.AccessRequest{{UserID: w.f.MemberID, ResourceID: w.f.ResourceID, Op: sdk.OpConnect, IP: netip.MustParseAddr("10.0.0.1")}}
	got, err := pol.Evaluate(t.Context(), w.f.OrgID, nil, q)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.True(t, got[0].Allow, "a positive control: the binding allows")

	draft := forbid(t, w.f.MemberID)
	got, err = pol.Evaluate(t.Context(), w.f.OrgID, []sdk.PolicyDraft{draft}, q)
	require.NoError(t, err)
	assert.False(t, got[0].Allow)
	assert.Contains(t, got[0].Reasons, "custom:"+draft.ID.String()+":0")

	bad, err := protojson.Marshal(&werbotv1.CreateCustomPolicyRequest{Name: "bad", Enabled: true, Cedar: "permit ("})
	require.NoError(t, err)
	_, err = pol.Evaluate(t.Context(), w.f.OrgID, []sdk.PolicyDraft{{Kind: sdk.PolicyDraftCustom, ID: uuid.New(), Spec: bad}}, q)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	assert.Contains(t, err.Error(), policy.ValidateCustom("permit (").Error(), "the Cedar text is kept")
}

func TestHostPolicySimulate(t *testing.T) {
	w := newPolicyWorld(t)
	pol := w.policy(t)
	for _, days := range []int{1, 3, 9} {
		w.startSession(t, w.f.MemberID, time.Now().Add(-time.Duration(days)*24*time.Hour), "terminal", "")
	}
	w.startSession(t, w.f.OtherMemberID, time.Now().Add(-2*24*time.Hour), "terminal", "") // denied before and after: no change
	w.startSession(t, w.f.MemberID, time.Now().Add(-time.Hour), "exec", "internal:sftp")  // decided by the sftp action: skipped
	w.startSession(t, w.f.MemberID, time.Now().Add(-11*24*time.Hour), "terminal", "")     // outside the window
	to := time.Now().Add(time.Minute)
	drafts := []sdk.PolicyDraft{forbid(t, w.f.MemberID)}

	sim, err := pol.Simulate(t.Context(), w.f.OrgID, drafts, to.Add(-10*24*time.Hour), to)
	require.NoError(t, err)
	assert.Equal(t, 4, sim.Evaluated)
	assert.Equal(t, 1, sim.Skipped)
	assert.False(t, sim.Truncated)
	assert.Equal(t, []int{0, 3, 0}, []int{sim.BecameAllowed, sim.BecameDenied, sim.ObligationsChanged})
	require.Len(t, sim.Examples, 3)
	for i, c := range sim.Examples {
		assert.Equal(t, sdk.BecameDenied, c.Direction)
		assert.Equal(t, session.SourceSessionStart, c.Record.Source)
		assert.Equal(t, w.f.MemberID, c.Record.Request.UserID)
		assert.True(t, c.Before.Allow)
		assert.False(t, c.After.Allow)
		if i > 0 {
			assert.True(t, c.Record.At.Before(sim.Examples[i-1].Record.At), "newest first")
		}
	}
	var drafted int
	require.NoError(t, w.sys.QueryRow(t.Context(), "SELECT count(*) FROM custom_policy").Scan(&drafted))
	assert.Zero(t, drafted, "the draft is never stored")

	_, err = pol.Simulate(t.Context(), w.f.OrgID, drafts, to.Add(-SimulateMaxWindow), to)
	require.NoError(t, err, "a positive control: a window of 90 days")
	for name, from := range map[string]time.Time{"91 days": to.Add(-SimulateMaxWindow - 24*time.Hour), "to before from": to.Add(time.Hour), "empty": to} {
		_, err = pol.Simulate(t.Context(), w.f.OrgID, drafts, from, to)
		require.ErrorIs(t, err, sdk.ErrInvalidArgument, name)
	}
}

// TestHostPolicySimulateTruncated: a source with more than
// SimulatePerSource records is cut to its newest and the simulation says so.
func TestHostPolicySimulateTruncated(t *testing.T) {
	w := newPolicyWorld(t)
	_, err := w.sys.Exec(t.Context(), `INSERT INTO session (org_id, user_id, resource_id, gateway_id, gateway_instance_id, client_ip, started_at)
		SELECT $1, $2, $3, $4, $5, '10.0.0.1', now() - i * interval '1 second' FROM generate_series(1, $6::int) i`,
		w.f.OrgID, w.f.MemberID, w.f.ResourceID, w.f.GatewayID, w.f.InstanceID, SimulatePerSource+1)
	require.NoError(t, err)
	sim, err := w.policy(t).Simulate(t.Context(), w.f.OrgID, nil, time.Now().Add(-24*time.Hour), time.Now().Add(time.Minute))
	require.NoError(t, err)
	assert.True(t, sim.Truncated)
	assert.Equal(t, SimulatePerSource, sim.Evaluated)
}

// TestHostPolicySimulateRecordedTime: a record is decided again at the time
// it was recorded: a schedule allowing only that hour changes nothing, one
// allowing another hour denies it.
func TestHostPolicySimulateRecordedTime(t *testing.T) {
	w := newPolicyWorld(t)
	pol := w.policy(t)
	at := time.Now().UTC().Add(-3 * 24 * time.Hour).Truncate(time.Second) // another weekday than today
	w.startSession(t, w.f.MemberID, at, "terminal", "")
	schedule := func(hour int) []sdk.PolicyDraft {
		spec, err := protojson.Marshal(&werbotv1.SetResourceRulesRequest{Schedule: []*werbotv1.ScheduleSlot{
			{Weekday: int32(at.Weekday()), Hour: int32(hour)}}}) //nolint:gosec // 0-6 and 0-23
		require.NoError(t, err)
		return []sdk.PolicyDraft{{Kind: sdk.PolicyDraftResourceRules, ID: w.f.ResourceID, Spec: spec}}
	}
	from, to := at.Add(-time.Hour), time.Now().Add(time.Minute)
	sim, err := pol.Simulate(t.Context(), w.f.OrgID, schedule((at.Hour()+1)%24), from, to)
	require.NoError(t, err)
	assert.Equal(t, 1, sim.BecameDenied, "a positive control: the schedule draft takes effect")
	sim, err = pol.Simulate(t.Context(), w.f.OrgID, schedule(at.Hour()), from, to)
	require.NoError(t, err)
	assert.Equal(t, []int{1, 0, 0, 0}, []int{sim.Evaluated, sim.BecameAllowed, sim.BecameDenied, sim.ObligationsChanged})
}

func TestHostPolicySchema(t *testing.T) {
	w := newPolicyWorld(t)
	pol := w.policy(t)
	assert.Equal(t, policy.Schema(), pol.Schema())
	assert.Contains(t, pol.Schema(), "namespace Werbot {")
	assert.Contains(t, pol.Schema(), "entity User in [Team];")
	assert.Contains(t, pol.Schema(), `"ssh.connect"`)
}

func TestHostAuditRetention(t *testing.T) {
	assert.Equal(t, 8760*time.Hour, keepHost(t, Config{AuditRetention: 8760 * time.Hour}, sdk.Module{Name: "t"}).AuditRetention())
	assert.Zero(t, keepHost(t, Config{}, sdk.Module{Name: "t"}).AuditRetention(), "0 keeps forever")
}
