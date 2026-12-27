package instance_test

import (
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/gen/werbot/v1/werbotv1connect"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestInstanceAuditAddress: what an instance admin does to an organization or an account
// invites an owner and ends sign-ins, runs, sessions and support accesses in organizations.
// Their audit logs have the events without the address of the admin, that of the
// installation has it. An owner who deletes the own organization is in its log with the
// address.
func TestInstanceAuditAddress(t *testing.T) {
	s := newStand(t)
	suspended, deleted, left, own := s.NewOrg(t, "a"), s.NewOrg(t, "b"), s.NewOrg(t, "c"), s.NewOrg(t, "d")
	s.livesIn(t, suspended, suspended.Member)
	staff, request := dbtest.NewSupport(t, s.Pool, deleted)
	gone, other := dbtest.NewSupport(t, s.Pool, left)
	dbtest.GrantSupport(t, s.Pool, request)
	dbtest.GrantSupport(t, s.Pool, other)
	s.livesIn(t, deleted, deleted.Member)
	s.livesIn(t, left, gone)
	s.livesIn(t, own, own.Member)
	s.exec(t, "UPDATE session SET user_id = $1 WHERE id = $2", staff, deleted.Session)
	s.exec(t, "UPDATE session SET user_id = $1 WHERE id = $2", gone, left.Session)
	var start time.Time
	require.NoError(t, s.Pool.QueryRow(t.Context(), "SELECT clock_timestamp()").Scan(&start))

	created, err := s.api.CreateOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceCreateOrganizationRequest{
		Name: "Globex", OwnerEmail: "hank@example.test"}))
	require.NoError(t, err)
	_, err = s.api.SuspendOrganization(t.Context(), connect.NewRequest(&werbotv1.SuspendOrganizationRequest{OrgId: suspended.ID.String()}))
	require.NoError(t, err)
	_, err = s.api.DeleteOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceDeleteOrganizationRequest{OrgId: deleted.ID.String()}))
	require.NoError(t, err)
	_, err = s.api.DeleteUser(t.Context(), connect.NewRequest(&werbotv1.DeleteUserRequest{Email: s.emailOf(t, gone)}))
	require.NoError(t, err)
	_, err = werbotv1connect.NewOrganizationServiceClient(s.ClientAs(t, own, own.Owner), s.URL).DeleteOrganization(t.Context(),
		connect.NewRequest(&werbotv1.DeleteOrganizationRequest{ConfirmName: own.Name}))
	require.NoError(t, err)

	for _, tc := range []struct{ where, want string }{
		{"org_id = '" + created.Msg.GetOrganization().GetId() + "'", "member.invite none"},
		{"org_id = '" + suspended.ID.String() + "'", "agent.run.end none, organization.suspend none"},
		{"org_id = '" + deleted.ID.String() + "'", "agent.run.end none, organization.delete none, session.terminate none, support_access.end none"},
		{"org_id = '" + left.ID.String() + "'", "agent.run.end none, session.terminate none, support_access.end none"},
		{"org_id = '" + own.ID.String() + "'", "agent.run.end 127.0.0.1, organization.delete 127.0.0.1"},
		{"org_id IS NULL AND action NOT LIKE '%support_access%'", "instance.org.create 127.0.0.1, instance.org.delete 127.0.0.1, instance.org.suspend 127.0.0.1, instance.user.delete 127.0.0.1"},
	} {
		var got string
		require.NoError(t, s.Pool.QueryRow(t.Context(), `SELECT string_agg(DISTINCT action || ' ' || coalesce(host(ip), 'none'), ', ')
			FROM audit_event WHERE created_at >= $1 AND `+tc.where, start).Scan(&got))
		assert.Equal(t, tc.want, got)
	}
}
