package system_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/pkg/werbot/werbottest"
	"github.com/werbot/werbot/sdk"
)

// orgPlans is a source of plans; it fails for an organization in down.
type orgPlans struct {
	mu    sync.Mutex
	plans map[uuid.UUID]sdk.Plan
	down  map[uuid.UUID]bool
}

func (p *orgPlans) Plan(_ context.Context, orgID uuid.UUID) (sdk.Plan, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.down[orgID] {
		return sdk.Plan{}, errors.New("down")
	}
	return p.plans[orgID], nil
}

// licensed are the features of the license, in its order.
var licensed = []sdk.Feature{sdk.FeatureSCIM, sdk.FeatureSAML, sdk.FeatureLDAP}

// featuresAs is GetFeatures as user of tn.
func featuresAs(t *testing.T, srv *werbottest.Server, tn werbottest.Tenant, user uuid.UUID) *werbotv1.GetFeaturesResponse {
	t.Helper()
	res, err := werbotv1connect.NewSystemServiceClient(srv.ClientAs(t, tn, user), srv.URL).
		GetFeatures(t.Context(), connect.NewRequest(&werbotv1.GetFeaturesRequest{}))
	require.NoError(t, err)
	return res.Msg
}

// mark makes a subject of tn active on the UTC day of at.
func mark(t *testing.T, srv *werbottest.Server, tn werbottest.Tenant, kind string, id uuid.UUID, at time.Time) {
	t.Helper()
	_, err := srv.Pool.Exec(t.Context(), "INSERT INTO usage_daily (org_id, day, kind, subject_id) VALUES ($1, $2, $3, $4)",
		tn.ID, at.UTC(), kind, id)
	require.NoError(t, err)
}

func orgLimit(t *testing.T, srv *werbottest.Server, tn werbottest.Tenant, l sdk.Limit, v int) {
	t.Helper()
	_, err := srv.Pool.Exec(t.Context(), `INSERT INTO org_limit (org_id, "limit", value, set_by) VALUES ($1, $2, $3, 'test')`, tn.ID, l, v)
	require.NoError(t, err)
}

func used(res *werbotv1.GetFeaturesResponse) [2]int64 {
	return [2]int64{res.GetUsagePeriod().GetHumans(), res.GetUsagePeriod().GetAgents()}
}

// TestGetFeaturesPlan: the features, plan, limits and counts are those of the
// caller's organization.
func TestGetFeaturesPlan(t *testing.T) {
	src := &orgPlans{plans: map[uuid.UUID]sdk.Plan{}}
	srv := werbottest.Start(t, werbottest.Options{Features: licensed, Plans: src})
	a, b := srv.NewOrg(t, "a"), srv.NewOrg(t, "b")
	src.plans[a.ID] = sdk.Plan{Name: "free", State: sdk.PlanFree, Features: []sdk.Feature{sdk.FeatureLDAP, sdk.FeatureSAML},
		Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: 5, sdk.LimitGatewayPools: 3, sdk.LimitAuditRetentionDays: 0}}
	src.plans[b.ID] = sdk.Plan{Name: "team", Features: []sdk.Feature{sdk.FeatureSCIM}}
	orgLimit(t, srv, a, sdk.LimitActiveHumans, 2)
	orgLimit(t, srv, a, sdk.LimitActiveAgents, 4)
	// Read once; a run across midnight counts the same: no row is on the last
	// day of the 30 (TestPeriod of internal/usage holds that edge).
	now := time.Now()
	mark(t, srv, a, "human", a.Owner, now)
	mark(t, srv, a, "human", a.Admin, now.AddDate(0, 0, -28))
	mark(t, srv, a, "human", a.Member, now.AddDate(0, 0, -30)) // before the 30 days
	mark(t, srv, a, "agent", a.Agent, now)
	mark(t, srv, b, "human", b.Owner, now)

	for _, user := range []uuid.UUID{a.Owner, a.Admin} {
		got := featuresAs(t, srv, a, user)
		assert.Equal(t, []string{"saml", "ldap"}, got.GetFeatures(), "in the order of the license")
		assert.Equal(t, "free", got.GetPlan())
		assert.Equal(t, "free", got.GetPlanState())
		assert.Equal(t, map[string]int64{"active_humans": 2, "active_agents": 4, "gateway_pools": 3}, got.GetPlanLimits())
		assert.Equal(t, [2]int64{2, 1}, used(got))
		assert.Nil(t, got.GetLimits(), "license details stay with the instance admin")
		assert.Nil(t, got.GetExpiresAt())
	}

	got := featuresAs(t, srv, b, b.Owner)
	assert.Equal(t, []string{"scim"}, got.GetFeatures())
	assert.Equal(t, "team", got.GetPlan())
	assert.Equal(t, "active", got.GetPlanState())
	assert.Empty(t, got.GetPlanLimits())
	assert.Equal(t, [2]int64{1, 0}, used(got))

	assert.Equal(t, []string{"saml", "ldap"}, featuresAs(t, srv, a, a.Owner).GetFeatures(), "the license is left as it was")
}

// TestGetFeaturesPlanMember: a member gets the plan, no limits and no counts,
// an instance admin who is a plain member too.
func TestGetFeaturesPlanMember(t *testing.T) {
	src := &orgPlans{plans: map[uuid.UUID]sdk.Plan{}}
	srv := werbottest.Start(t, werbottest.Options{Features: licensed, Plans: src})
	a := srv.NewOrg(t, "a")
	src.plans[a.ID] = sdk.Plan{Name: "free", State: sdk.PlanFrozen, Features: []sdk.Feature{sdk.FeatureSAML},
		Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: 5}}
	mark(t, srv, a, "human", a.Owner, time.Now())

	owner := featuresAs(t, srv, a, a.Owner)
	require.NotEmpty(t, owner.GetPlanLimits(), "control")
	require.NotNil(t, owner.GetUsagePeriod(), "control")

	got := featuresAs(t, srv, a, a.Member)
	assert.Equal(t, []string{"saml"}, got.GetFeatures())
	assert.Equal(t, "free", got.GetPlan())
	assert.Equal(t, "frozen", got.GetPlanState())
	assert.Empty(t, got.GetPlanLimits())
	assert.Nil(t, got.GetUsagePeriod())

	_, err := srv.Pool.Exec(t.Context(), "UPDATE users SET instance_admin = true WHERE id = $1", a.Member)
	require.NoError(t, err)
	admin := featuresAs(t, srv, a, a.Member)
	require.NotNil(t, admin.GetExpiresAt(), "control: an instance admin gets the license details")
	assert.Empty(t, admin.GetPlanLimits())
	assert.Nil(t, admin.GetUsagePeriod())
}

// TestGetFeaturesPlanUnknown: with no plan known, the license decides the
// features and no limit applies.
func TestGetFeaturesPlanUnknown(t *testing.T) {
	src := &orgPlans{plans: map[uuid.UUID]sdk.Plan{}, down: map[uuid.UUID]bool{}}
	srv := werbottest.Start(t, werbottest.Options{Features: licensed, Plans: src})
	a, b := srv.NewOrg(t, "a"), srv.NewOrg(t, "b")
	src.plans[a.ID] = sdk.Plan{Name: "free", Limits: map[sdk.Limit]int64{sdk.LimitActiveHumans: 5}}
	src.down[b.ID] = true
	orgLimit(t, srv, b, sdk.LimitActiveHumans, 2)

	known := featuresAs(t, srv, a, a.Owner)
	require.Equal(t, "free", known.GetPlan(), "control")
	require.Empty(t, known.GetFeatures(), "control")

	got := featuresAs(t, srv, b, b.Owner)
	assert.Equal(t, []string{"scim", "saml", "ldap"}, got.GetFeatures())
	assert.Empty(t, got.GetPlan())
	assert.Empty(t, got.GetPlanState())
	assert.Empty(t, got.GetPlanLimits())
}

// TestGetFeaturesNoPlanSource: without a source of plans the features are
// those of the license, one this server does not know included, the plan is
// active and only org_limit limits.
func TestGetFeaturesNoPlanSource(t *testing.T) {
	srv := werbottest.Start(t, werbottest.Options{Features: []sdk.Feature{sdk.FeatureSCIM, "of_a_newer_server", sdk.FeatureSAML}})
	a, b := srv.NewOrg(t, "a"), srv.NewOrg(t, "b")
	orgLimit(t, srv, b, sdk.LimitGatewayPools, 1)

	got := featuresAs(t, srv, a, a.Owner)
	assert.Equal(t, []string{"scim", "of_a_newer_server", "saml"}, got.GetFeatures())
	assert.Empty(t, got.GetPlan())
	assert.Equal(t, "active", got.GetPlanState())
	assert.Empty(t, got.GetPlanLimits())
	assert.Equal(t, map[string]int64{"gateway_pools": 1}, featuresAs(t, srv, b, b.Owner).GetPlanLimits())
}
