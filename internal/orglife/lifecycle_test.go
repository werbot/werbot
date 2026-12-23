package orglife

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/principal"
)

const (
	refusedSuspended = "organization suspended: failed precondition"
	refusedPending   = "organization pending deletion: failed precondition"
	refusedPurging   = "organization is being purged: failed precondition"
)

// TestInstanceSuspendResume: an instance admin suspends an active organization and
// makes it active again. Everybody is signed out of A at the suspension, both
// channels tell the servers, and both journals have the change: that of the
// installation with who did it. B stays as it is.
func TestInstanceSuspendResume(t *testing.T) {
	r := newLifeRig(t)
	ofB, id := r.row(t, r.b.ID), r.a.ID.String()
	both := []string{"werbot_org_changed " + id, "werbot_org_state_changed " + id}
	require.Equal(t, "active | f | f | 1", r.row(t, r.a.ID), "control")
	require.EqualError(t, r.life.Resume(t.Context(), r.admin, r.a.ID), "organization is active: failed precondition")

	assert.Equal(t, both, r.notified(t, func() { require.NoError(t, r.life.Suspend(t.Context(), r.admin, r.a.ID)) }))
	assert.Equal(t, "suspended | f | f | 0 | organization.suspend | instance.org.suspend", r.row(t, r.a.ID))
	assert.Equal(t, `system organization `+id+` {"by": "instance_admin"} f`, r.event(t, "organization.suspend"))
	assert.Equal(t, `user `+r.b.Owner.String()+` organization `+id+` {"name": "`+r.a.Name+`", "org_id": "`+id+`"} f`, r.event(t, "instance.org.suspend"))
	assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM usage_daily WHERE org_id = $1 AND subject_id = $2", r.a.ID, r.b.Owner), "the admin is not active in A")
	require.EqualError(t, r.life.Suspend(t.Context(), r.admin, r.a.ID), refusedSuspended)

	assert.Equal(t, both, r.notified(t, func() { require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID)) }))
	assert.Equal(t, "active | f | f | 0 | organization.suspend,organization.resume | instance.org.suspend,instance.org.resume", r.row(t, r.a.ID))

	r.signOutErr = errors.New("lost")
	assert.Error(t, r.life.Suspend(t.Context(), r.admin, r.a.ID))
	assert.Contains(t, r.row(t, r.a.ID), "active | f", "nobody signed out: nothing happened")
	assert.Equal(t, ofB, r.row(t, r.b.ID))
	for name, do := range map[string]func(uuid.UUID) error{
		"suspend": func(id uuid.UUID) error { return r.life.Suspend(t.Context(), r.admin, id) },
		"resume":  func(id uuid.UUID) error { return r.life.Resume(t.Context(), r.admin, id) },
		"delete":  func(id uuid.UUID) error { _, err := r.life.DeleteByAdmin(t.Context(), r.admin, id); return err },
	} {
		assert.EqualError(t, do(uuid.New()), "organization not found: not found", name)
	}
}

// TestRestoreOrganization: an owner takes the deletion back that an owner asked
// for, not that of an instance admin and not one whose account is gone; an
// instance admin takes back each. The other owner of A may do it too.
func TestRestoreOrganization(t *testing.T) {
	r := newLifeRig(t)
	ofB := r.row(t, r.b.ID)
	require.EqualError(t, r.life.Restore(t.Context(), ownerOf(r.a)), "organization is not pending deletion: failed precondition", "active")
	require.NoError(t, r.life.Suspend(t.Context(), r.admin, r.a.ID))
	require.EqualError(t, r.life.Restore(t.Context(), ownerOf(r.a)), "organization is not pending deletion: failed precondition", "suspended")

	_, err := r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID)
	require.NoError(t, err)
	const byAdmin = "organization deleted by instance admin: failed precondition"
	require.EqualError(t, r.life.Restore(t.Context(), ownerOf(r.a)), byAdmin)
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
	assert.Contains(t, r.row(t, r.a.ID), "active | f | f |", "no date and nobody who deleted it")

	r.exec(t, "UPDATE membership SET role = 'owner' WHERE org_id = $1 AND user_id = $2", r.a.ID, r.a.Admin)
	_, err = r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err)
	id := r.a.ID.String()
	other := principal.Principal{OrgID: r.a.ID, UserID: r.a.Admin, Role: principal.RoleOwner}
	assert.Equal(t, []string{"werbot_org_changed " + id, "werbot_org_state_changed " + id},
		r.notified(t, func() { require.NoError(t, r.life.Restore(t.Context(), other)) }))
	assert.Contains(t, r.row(t, r.a.ID), "active | f | f |")
	assert.Equal(t, "user "+r.a.Admin.String()+" organization "+id+" {} f", r.event(t, "organization.restore"))

	r.pending(t, r.a.ID, &r.a.Owner)
	r.exec(t, "UPDATE organization SET deleted_by = NULL WHERE id = $1", r.a.ID)
	require.EqualError(t, r.life.Restore(t.Context(), other), byAdmin, "nobody knows who it was")
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
	assert.Equal(t, ofB, r.row(t, r.b.ID))
}

// TestRestoreAfterPurgeStarted: once the purge has begun nobody brings the
// organization back, nor changes its state in another way.
func TestRestoreAfterPurgeStarted(t *testing.T) {
	r := newLifeRig(t)
	r.pending(t, r.a.ID, &r.a.Owner)
	require.NoError(t, r.life.Restore(t.Context(), ownerOf(r.a)), "control: the owner")
	r.pending(t, r.a.ID, &r.a.Owner)
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID), "control: the admin")

	r.pending(t, r.a.ID, &r.a.Owner)
	r.exec(t, "UPDATE organization SET purge_started_at = now() WHERE id = $1", r.a.ID)
	before := r.row(t, r.a.ID)
	_, deleted := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	_, deletedByAdmin := r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID)
	for name, err := range map[string]error{
		"restore": r.life.Restore(t.Context(), ownerOf(r.a)), "resume": r.life.Resume(t.Context(), r.admin, r.a.ID),
		"suspend": r.life.Suspend(t.Context(), r.admin, r.a.ID), "delete": deleted, "delete by the admin": deletedByAdmin,
	} {
		assert.EqualError(t, err, refusedPurging, name)
	}
	assert.Equal(t, before, r.row(t, r.a.ID))
}

// TestLifecycleRoles: only an owner deletes and restores the own organization.
func TestLifecycleRoles(t *testing.T) {
	r := newLifeRig(t)
	h := NewLifecycleHandler(r.life)
	del := connect.NewRequest(&werbotv1.DeleteOrganizationRequest{ConfirmName: r.a.Name})
	restore := connect.NewRequest(&werbotv1.RestoreOrganizationRequest{})
	for _, state := range []string{"active", "pending_deletion"} {
		if state != "active" {
			r.pending(t, r.a.ID, &r.a.Owner)
		}
		before := r.row(t, r.a.ID)
		for _, role := range []string{principal.RoleAdmin, principal.RoleMember} {
			_, err := h.DeleteOrganization(as(t, r.a, role), del)
			assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), role)
			_, err = h.RestoreOrganization(as(t, r.a, role), restore)
			assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), role)
		}
		_, err := h.DeleteOrganization(t.Context(), del)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
		_, err = h.RestoreOrganization(t.Context(), restore)
		assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
		assert.Equal(t, before, r.row(t, r.a.ID), state)
	}
	_, err := h.RestoreOrganization(owner(t, r.a), restore)
	require.NoError(t, err, "control")
	res, err := h.DeleteOrganization(owner(t, r.a), del)
	require.NoError(t, err, "control")
	assert.True(t, res.Msg.GetPurgeAfter().IsValid())
}
