package app

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The methods about instance admins.
const (
	listAdmins  = "/werbot.v1.InstanceService/ListInstanceAdmins"
	removeAdmin = "/werbot.v1.InstanceService/RemoveInstanceAdmin"
)

// removals counts the events of sam losing the right of an instance admin to the owner of
// the installation.
func (s *supportRPC) removals(t *testing.T) (n int) {
	t.Helper()
	require.NoError(t, s.sys.QueryRow(t.Context(), `SELECT count(*) FROM audit_event WHERE org_id IS NULL AND action = 'instance.admin.remove'
		AND target_id = $1::uuid::text AND actor_user_id <> $1::uuid AND ip IS NOT NULL AND data->>'email' = (SELECT email FROM users WHERE id = $1::uuid)`, s.sam).Scan(&n))
	return n
}

// TestRemoveInstanceAdminWaitingRequest: on a built server a request that waits ends with
// the right of the person: the customer reads why, once, and cannot approve it. B keeps
// its rows.
func TestRemoveInstanceAdminWaitingRequest(t *testing.T) {
	s := startSupportRPC(t)
	untouched := s.untouched(t, s.other.ID, s.home)
	id := s.waiting(t)
	body := `{"userId": "` + s.sam.String() + `"}`
	assert.Contains(t, s.ok(t, s.samHome, listAdmins, "{}"), s.sam.String(), "control")
	s.refused(t, s.support, removeAdmin, body, supportRefused)
	require.Equal(t, "pending", s.status(t, id))

	s.ok(t, s.inB, removeAdmin, body)
	assert.Equal(t, "expired", s.status(t, id))
	assert.Equal(t, 1, s.removals(t))
	assert.Equal(t, map[string]int{"support_access.expire": 1}, s.journal(t, &s.customer.ID, id))
	assert.Empty(t, s.journal(t, nil, id), "the installation has the event of the removal")
	s.refused(t, s.owner, approveSupport, byID(id), "request is not pending")
	assert.Equal(t, "expired", s.status(t, id))
	s.refused(t, s.samHome, listAdmins, "{}", "instance admin required")
	s.refused(t, s.samHome, requestAccess, askFor(s.customer.ID), "instance admin required")
	s.ok(t, s.samHome, whoAmI, "{}")
	untouched()
}
