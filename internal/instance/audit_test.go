package instance_test

import (
	"context"
	"testing"

	"connectrpc.com/connect"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestInstanceAuditWithChange: a change whose installation event cannot be
// written does not happen.
func TestInstanceAuditWithChange(t *testing.T) {
	s := newStand(t)
	a := s.NewOrg(t, "a")
	all := calls(s.api, s.targets(t, a.Member))
	changes := map[string]func(context.Context) error{"own organization": func(context.Context) error {
		_, err := s.create(t, s.Client, "Own")
		return err
	}}
	for _, name := range []string{"CreateOrganization", "UpdateInstanceSettings", "DeleteUser", "SuspendOrganization", "ResumeOrganization", "DeleteOrganization"} {
		changes[name] = all[name]
	}
	owner := dbtest.OwnerPool(t, s.Pool)
	schema := func(sql string) {
		t.Helper()
		_, err := owner.Exec(t.Context(), sql)
		require.NoError(t, err)
	}
	state := func() map[string]int {
		return map[string]int{"organizations": s.count(t, "organization"), "invitations": s.count(t, "one_time_token"),
			"users": s.count(t, "users"), "default settings": s.count(t, "installation WHERE org_creation = 'admins'"),
			"events": s.count(t, "audit_event"), "active": s.count(t, "organization WHERE state = 'active'"),
			"deleted": s.count(t, "organization WHERE state = 'pending_deletion'")}
	}
	before := state()

	schema("ALTER TABLE audit_event ADD CONSTRAINT no_instance_events CHECK (action NOT LIKE 'instance.%') NOT VALID")
	for name, change := range changes {
		assert.Equal(t, connect.CodeInternal, connect.CodeOf(change(t.Context())), name)
		assert.Equal(t, before, state(), name)
	}
	schema("ALTER TABLE audit_event DROP CONSTRAINT no_instance_events")
	for name, change := range changes {
		require.NoError(t, change(t.Context()), "control: %s", name)
	}
	assert.NotEqual(t, before, state())
}
