package orglife

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// cloudTables are the tables with an org_id of the module cloud of werbot-ee.
const cloudTables = `
CREATE TABLE ee_cloud_org_plan (org_id uuid, plan text, state text, stripe_customer text, stripe_subscription text,
	checkout_session text,
	trial_end timestamptz, frozen_at timestamptz, period_start timestamptz, period_end timestamptz, updated_at timestamptz);
CREATE TABLE ee_cloud_abuse (id uuid DEFAULT uuidv7(), org_id uuid, email text, ip inet, reason text, status text,
	resolved_by uuid, resolved_at timestamptz, created_at timestamptz);
SELECT werbot_org_rls('ee_cloud_org_plan'), werbot_org_rls('ee_cloud_abuse')`

// ofCloud are the names in stale that belong to the module cloud.
func ofCloud(stale []string) []string {
	return slices.DeleteFunc(stale, func(name string) bool { return !strings.HasPrefix(name, "ee_cloud_") })
}

// TestExportCloudTables: an export has the plan of the organization without the ids
// at the payment provider, and the reports about it without the person who tried to
// sign up and the operator who closed them.
func TestExportCloudTables(t *testing.T) {
	t.Parallel()
	r := newExportRig(t, "")
	r.ddl(t, cloudTables)
	r.exec(t, `INSERT INTO ee_cloud_org_plan (org_id, plan, state, stripe_customer, stripe_subscription, checkout_session) VALUES
		($1, 'team', 'active', 'leak-1', 'leak-2', 'leak-4'), ($2, 'enterprise', 'active', '', '', '')`, r.a.ID, r.b.ID)
	r.exec(t, `INSERT INTO ee_cloud_abuse (org_id, email, ip, reason, status, resolved_by) VALUES
		($1, 'leak-3@example.test', '192.0.2.7', 'rate_ip', 'resolved', $3), ($2, '', NULL, 'disposable', 'open', NULL)`, r.a.ID, r.b.ID, r.b.Owner)

	columns := r.columns(t)
	assert.Empty(t, undecided(columns))
	assert.Empty(t, ofCloud(StaleExportDecisions(columns)), "every decision is about a column and has an effect")

	files := r.export(t, r.a.ID)
	plan, abuse := rows(t, files["tables/ee_cloud_org_plan.ndjson"]), rows(t, files["tables/ee_cloud_abuse.ndjson"])
	require.Len(t, plan, 1)
	require.Len(t, abuse, 1)
	assert.Equal(t, map[string]any{"org_id": r.a.ID.String(), "plan": "team", "state": "active", "trial_end": nil, "frozen_at": nil,
		"period_start": nil, "period_end": nil, "updated_at": nil}, plan[0])
	delete(abuse[0], "id")
	assert.Equal(t, map[string]any{"org_id": r.a.ID.String(), "reason": "rate_ip", "status": "resolved", "resolved_at": nil, "created_at": nil}, abuse[0])
}
