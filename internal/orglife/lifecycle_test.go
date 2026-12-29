package orglife

import (
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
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
// for, not that of an instance admin, who may be an owner too, and not one of an
// account that is gone or no owner any more; an instance admin takes back each. The other owner of A may do it too.
func TestRestoreOrganization(t *testing.T) {
	r := newLifeRig(t)
	ofB := r.row(t, r.b.ID)
	require.EqualError(t, r.life.Restore(t.Context(), ownerOf(r.a)), "organization is not pending deletion: failed precondition", "active")
	require.NoError(t, r.life.Suspend(t.Context(), r.admin, r.a.ID))
	require.EqualError(t, r.life.Restore(t.Context(), ownerOf(r.a)), "organization is not pending deletion: failed precondition", "suspended")

	_, err := r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID)
	require.NoError(t, err)
	const byAdmin = "only an instance admin can restore this organization: failed precondition"
	require.EqualError(t, r.life.Restore(t.Context(), ownerOf(r.a)), byAdmin)
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
	assert.Contains(t, r.row(t, r.a.ID), "active | f | f |", "no date and nobody who deleted it")

	r.exec(t, "UPDATE membership SET role = 'owner' WHERE org_id = $1 AND user_id = $2", r.a.ID, r.a.Admin)
	r.exec(t, "INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'owner')", r.a.ID, r.b.Owner)
	require.NoError(t, r.life.Suspend(t.Context(), r.admin, r.a.ID))
	_, err = r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID)
	require.NoError(t, err, "an instance admin who is an owner of A too")
	for _, user := range []uuid.UUID{r.a.Owner, r.b.Owner} {
		p := principal.Principal{OrgID: r.a.ID, UserID: user, Role: principal.RoleOwner}
		require.EqualError(t, r.life.Restore(t.Context(), p), byAdmin, "the suspension would end")
	}
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
	r.exec(t, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", r.a.ID, r.b.Owner)

	_, err = r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err)
	id := r.a.ID.String()
	other := principal.Principal{OrgID: r.a.ID, UserID: r.a.Admin, Role: principal.RoleOwner}
	assert.Equal(t, []string{"werbot_org_changed " + id, "werbot_org_state_changed " + id},
		r.notified(t, func() { require.NoError(t, r.life.Restore(t.Context(), other)) }))
	assert.Contains(t, r.row(t, r.a.ID), "active | f | f |")
	assert.Equal(t, "user "+r.a.Admin.String()+" organization "+id+" {} f", r.event(t, "organization.restore"))

	r.pending(t, r.a.ID, nil)
	require.EqualError(t, r.life.Restore(t.Context(), other), byAdmin, "the account is gone")
	r.pending(t, r.a.ID, &r.a.Member)
	require.EqualError(t, r.life.Restore(t.Context(), other), byAdmin, "no owner any more")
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

// TestLifecycleCallerLost: who lost the role or the flag since the request came
// changes nothing, also when that happens while the change waits for the lock.
func TestLifecycleCallerLost(t *testing.T) {
	r := newLifeRig(t)
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.b.Admin) // stays one
	calls := map[string]struct {
		state, refused string
		do             func() error
	}{
		"delete":          {"active", "permission denied", func() error { _, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name); return err }},
		"restore":         {"pending_deletion", "permission denied", func() error { return r.life.Restore(t.Context(), ownerOf(r.a)) }},
		"suspend":         {"active", "instance admin required: permission denied", func() error { return r.life.Suspend(t.Context(), r.admin, r.a.ID) }},
		"block":           {"active", "instance admin required: permission denied", func() error { return r.life.Block(t.Context(), r.admin, r.a.ID) }},
		"resume":          {"suspended", "instance admin required: permission denied", func() error { return r.life.Resume(t.Context(), r.admin, r.a.ID) }},
		"delete by admin": {"active", "instance admin required: permission denied", func() error { _, err := r.life.DeleteByAdmin(t.Context(), r.admin, r.a.ID); return err }},
	}
	lost := map[string][]string{
		"permission denied": {"UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2",
			"UPDATE membership SET disabled_at = now(), disabled_reason = 'test' WHERE org_id = $1 AND user_id = $2"},
		"instance admin required: permission denied": {"UPDATE users SET instance_admin = false WHERE id = $2 AND $1::uuid IS NOT NULL"},
	}
	for name, c := range calls {
		for _, change := range lost[c.refused] {
			r.exec(t, `UPDATE organization SET state = $2, deleted_by = $3, purge_after = CASE WHEN $2 = 'pending_deletion' THEN now() END WHERE id = $1`,
				r.a.ID, c.state, r.a.Owner)
			before := r.row(t, r.a.ID)
			done := make(chan error, 1)
			user := map[bool]uuid.UUID{true: r.a.Owner, false: r.admin.UserID}[c.refused == "permission denied"]
			require.NoError(t, r.life.system(t.Context(), func(tx pgx.Tx) error {
				if _, err := lockOrg(t.Context(), tx, r.a.ID); err != nil {
					return err
				}
				go func() { done <- c.do() }()
				r.waitLock(t, 1)
				_, err := tx.Exec(t.Context(), change, r.a.ID, user)
				return err
			}))
			assert.EqualError(t, <-done, c.refused, "%s: %s", name, change)
			assert.Equal(t, before, r.row(t, r.a.ID), "%s: %s", name, change)
			r.exec(t, "UPDATE membership SET role = 'owner', disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1 AND user_id = $2", r.a.ID, r.a.Owner)
			r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.b.Owner)
		}
		assert.NoError(t, c.do(), "control: %s", name)
	}
}
