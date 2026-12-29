package modules

import (
	"maps"
	"strings"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/identity"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestOrgsSetLimit: a quota is set, changed and removed with an event in both journals.
func TestOrgsSetLimit(t *testing.T) {
	r := newOrgsRig(t)
	stored := func() (n int) {
		return r.count(t, `SELECT coalesce(max(value), -1) FROM org_limit WHERE org_id = $1 AND "limit" = 'active_humans' AND set_by = $2`, r.c.ID, "msp:"+r.a.Admin.String())
	}
	id := r.c.ID.String()
	set := func(value int64, want any) {
		t.Helper()
		since := r.now(t)
		require.NoError(t, r.orgs.SetLimit(r.admin(t), r.c.ID, sdk.LimitActiveHumans, value))
		assert.Equal(t, int(value), stored())
		data := map[string]any{"limit": "active_humans", "value": want}
		inChild := map[string]any{"msp_parent_org_id": r.a.ID.String(), "msp_parent_org_name": r.a.Name}
		maps.Copy(inChild, data)
		assert.Equal(t, []orgEvent{{"org_limit.set", id, "", r.a.Admin, inChild}}, r.events(t, r.c.ID, since))
		data["child_id"], data["name"] = id, r.c.Name
		assert.Equal(t, []orgEvent{{"msp.child.limit", id, clientAddress, r.a.Admin, data}}, r.events(t, r.a.ID, since))
	}
	set(3, 3.0)
	set(0, 0.0)
	r.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", r.c.ID)
	set(5, 5.0)
	set(-1, nil)

	since := r.now(t)
	refusal(t, r.orgs.SetLimit(r.admin(t), r.c.ID, sdk.LimitActiveHumans, -1), connect.CodeNotFound, "quota not set", "twice")
	for _, l := range []sdk.Limit{sdk.LimitAuditRetentionDays, sdk.LimitRecordingRetentionDays, sdk.LimitStatementTimeoutMS, sdk.LimitOwnStorage, sdk.LimitAPIRate, sdk.LimitChildOrganizations, "bogus", ""} {
		for _, value := range []int64{1, -1} {
			refusal(t, r.orgs.SetLimit(r.admin(t), r.c.ID, l, value), connect.CodeInvalidArgument, "limit not settable: "+string(l), string(l))
		}
	}
	r.exec(t, "UPDATE organization SET state = 'pending_deletion', purge_after = now() + interval '30 days' WHERE id = $1", r.c.ID)
	refusal(t, r.orgs.SetLimit(r.admin(t), r.c.ID, sdk.LimitActiveHumans, 1), connect.CodeFailedPrecondition, "organization pending deletion", "deleted")
	r.exec(t, "UPDATE organization SET purge_started_at = now() WHERE id = $1", r.c.ID)
	refusal(t, r.orgs.SetLimit(r.admin(t), r.c.ID, sdk.LimitActiveHumans, 1), connect.CodeFailedPrecondition, "organization is being purged", "purging")
	assert.Empty(t, r.events(t, r.c.ID, since))
	assert.Empty(t, r.events(t, r.a.ID, since))
	assert.Zero(t, r.count(t, "SELECT count(*) FROM org_limit WHERE org_id = $1", r.c.ID))

	r.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL, purge_started_at = NULL WHERE id = $1", r.c.ID)
	for l := range parentSettable {
		require.NoError(t, r.orgs.SetLimit(r.admin(t), r.c.ID, l, 7), string(l))
	}
	assert.Equal(t, 4, r.count(t, "SELECT count(*) FROM org_limit WHERE org_id = $1", r.c.ID))
	r.untouched(t)
}

// TestOrgsCreateLimits: a bad name or address makes no organization, and a parent makes
// childCreateLimit children within the window; another parent has its own.
func TestOrgsCreateLimits(t *testing.T) {
	r := newOrgsRig(t)
	organizations := r.count(t, organizationsSQL)
	since := r.now(t)
	_, err := r.orgs.Create(r.admin(t), r.a.ID, "New", "no address")
	refusal(t, err, connect.CodeInvalidArgument, "a valid email is required", "address")
	counted := r.count(t, "SELECT count(*) FROM rate_limit")
	for range identity.LettersPerHour + 1 { // a bad name costs no letter
		_, err = r.orgs.Create(r.admin(t), r.a.ID, strings.Repeat("a", 129), "new@acme.test")
		refusal(t, err, connect.CodeInvalidArgument, "organization name", "name")
	}
	assert.Equal(t, counted, r.count(t, "SELECT count(*) FROM rate_limit"))
	assert.Equal(t, organizations, r.count(t, organizationsSQL))
	assert.Empty(t, r.events(t, r.a.ID, since))

	for i := range childCreateLimit - 1 { // the bad address counts
		_, err := r.orgs.Create(r.admin(t), r.a.ID, "New", uuid.NewString()+"@acme.test")
		require.NoError(t, err, i)
	}
	_, err = r.orgs.Create(r.admin(t), r.a.ID, "New", "last@acme.test")
	refusal(t, err, connect.CodeResourceExhausted, "too many organizations created", "over the limit")
	assert.Equal(t, organizations+childCreateLimit-1, r.count(t, organizationsSQL))
	r.untouched(t)
	_, err = r.orgs.Create(asUser(t, r.b, r.b.Owner, principal.RoleOwner), r.b.ID, "New", "last@acme.test")
	require.NoError(t, err, "B")
}
