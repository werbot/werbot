package instance_test

import (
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

// TestRestoreIdleOrganization: the owner of an organization that orglife.idle deleted
// restores it with the real call: the members, their access and the data are there, and the
// next run leaves it alone. The limit of Free organizations holds here too. An instance
// admin can do it as well.
func TestRestoreIdleOrganization(t *testing.T) {
	s := stand{Server: werbottest.Start(t, werbottest.Options{Features: []sdk.Feature{sdk.FeatureCloud}, Plans: &werbottest.PlanMap{},
		Env: map[string]string{"WERBOT_SMTP_HOST": "127.0.0.1", "WERBOT_SMTP_PORT": "9", "WERBOT_SMTP_FROM": "werbot@example.test"}})}
	s.letUsersCreate(t)
	run := func() {
		t.Helper()
		require.Equal(t, "completed", s.RunJob(t, "orglife.idle", struct{}{}, 20*time.Second))
	}
	run()
	require.Equal(t, 1, s.count(t, "audit_event WHERE action = 'instance.idle_count'"))
	s.exec(t, "SELECT werbot_month_partitions('audit_event', now() - interval '20 days', now())")
	s.exec(t, "UPDATE audit_event SET created_at = now() - interval '2 days' WHERE action = 'instance.idle_count'")

	a, hc, owned := s.ownsFree(t, "a", 3)
	org := owned[0]
	state := func() int { return s.count(t, "organization WHERE id = $1 AND state = 'active'", org) }
	idle := func() {
		t.Helper()
		s.exec(t, "UPDATE organization SET created_at = now() - interval '200 days' WHERE id = $1", org)
		s.exec(t, "DELETE FROM usage_daily WHERE org_id = $1", org)
		s.exec(t, "DELETE FROM user_session WHERE org_id = $1", org)
		s.exec(t, "DELETE FROM audit_event WHERE org_id = $1 OR data->>'org_id' = $1::uuid::text", org)
		s.exec(t, `INSERT INTO audit_event (org_id, actor_kind, action, target_type, target_id, data, created_at)
			VALUES ($1, 'system', 'organization.idle_notice', 'organization', '', jsonb_build_object('user_id', $2::uuid), now() - interval '16 days')`, org, a.Member)
	}
	idle()
	member := s.NewOrg(t, "b").Member
	s.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", org, member)
	before := s.rows(t, org)
	run()
	require.Zero(t, state(), "deleted")
	require.Equal(t, 1, s.count(t, "audit_event WHERE org_id = $1 AND action = 'organization.delete' AND data->>'by' = 'idle'", org))

	s.setState(t, s.made(t, hc, "Third"), sdk.PlanFree)
	s.notRestored(t, org, a.Member)
	s.setState(t, owned[1], sdk.PlanActive)
	require.NoError(t, s.restore(t, org, a.Member))
	require.Equal(t, 1, state())
	after := s.rows(t, org)
	for _, table := range []string{"audit_event", "usage_daily", "user_session"} {
		delete(before, table)
		delete(after, table)
	}
	assert.Equal(t, before, after, "all rows")
	for _, user := range []uuid.UUID{a.Member, member} {
		res, err := werbotv1connect.NewAuthServiceClient(s.ClientAs(t, werbottest.Tenant{ID: org}, user), s.URL).GetSession(t.Context(), connect.NewRequest(&werbotv1.GetSessionRequest{}))
		require.NoError(t, err)
		assert.Equal(t, org.String(), res.Msg.GetOrganization().GetId())
	}
	_, err := werbotv1connect.NewMemberServiceClient(s.ClientAs(t, werbottest.Tenant{ID: org}, a.Member), s.URL).ListMembers(t.Context(), connect.NewRequest(&werbotv1.ListMembersRequest{}))
	require.NoError(t, err, "the owner works in it")
	run()
	assert.Equal(t, 1, state(), "the next run")

	idle()
	run()
	require.Zero(t, state(), "deleted again")
	_, err = werbotv1connect.NewInstanceServiceClient(s.Client, s.URL).ResumeOrganization(t.Context(), connect.NewRequest(&werbotv1.ResumeOrganizationRequest{OrgId: org.String()}))
	require.NoError(t, err)
	s.exec(t, "DELETE FROM user_session WHERE org_id = $1", org)
	run()
	assert.Equal(t, 1, state(), "nobody has signed in since the instance admin resumed it")
	assert.Zero(t, s.count(t, "river_job WHERE kind = 'orglife.idle_notice' AND args->>'org_id' = $1::uuid::text", org), "and no letter")
}
