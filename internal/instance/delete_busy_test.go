package instance_test

import (
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestInstanceDeleteOrganizationBusy: somebody stands in the queue of a support access to
// the organization until the deletion has no time left. The answer says that it is still
// there, nothing has changed, and the same call gets through later.
func TestInstanceDeleteOrganizationBusy(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	staff, request := dbtest.NewSupport(t, s.Pool, a)
	dbtest.GrantSupport(t, s.Pool, request)
	del := func() error {
		_, err := s.api.DeleteOrganization(t.Context(), connect.NewRequest(&werbotv1.InstanceServiceDeleteOrganizationRequest{OrgId: a.ID.String()}))
		return err
	}
	held, err := s.Pool.Begin(t.Context())
	require.NoError(t, err)
	defer held.Rollback(t.Context()) //nolint:errcheck // a no-op after the first one
	_, err = held.Exec(t.Context(), "SELECT pg_advisory_xact_lock(support_end_queue($1, $2))", a.ID, staff)
	require.NoError(t, err)
	state := func() int { return s.count(t, "organization WHERE id = $1 AND state = 'active'", a.ID) }
	before, events := s.rows(t, a.ID), s.events(t, nil)

	assertCode(t, connect.CodeUnavailable, "the organization has not been deleted, try again later: unavailable", del(), "busy")
	assert.Equal(t, 1, state(), "active")
	assert.Equal(t, before, s.rows(t, a.ID))
	assert.Equal(t, events, s.events(t, nil))
	assert.Equal(t, "open", dbtest.SupportState(t, s.Pool, request))

	require.NoError(t, held.Rollback(t.Context()))
	require.NoError(t, del(), "control: the same call later")
	assert.Zero(t, state())
	assert.Zero(t, s.count(t, "support_access_request WHERE id = $1 AND status = 'active'", request))
}
