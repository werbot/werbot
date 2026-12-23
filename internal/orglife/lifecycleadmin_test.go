package orglife

import (
	"context"
	"fmt"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk/recordings"
)

const (
	refusedLastOfAdmin = "the last organization of an instance admin cannot be deleted: an instance admin must be able to manage the installation from another organization; " +
		"that takes an enabled membership in one that is not being deleted, and there a sign-in with a password or a verified email domain: failed precondition"

	refusedNoOtherOwner = "this organization cannot be deleted: no other organization that is not being deleted has an active owner: failed precondition"
)

// TestDeleteLastAdminOrganization: an instance admin keeps a membership with which to
// manage the installation in an organization that is not deleted.
func TestDeleteLastAdminOrganization(t *testing.T) {
	r := newLifeRig(t)
	r.deletes(t, month, "control: B has an instance admin")
	require.NoError(t, r.life.Suspend(t.Context(), r.admin, r.b.ID))
	r.deletes(t, month, "a suspended B counts: its admin can resume it")
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.b.ID))

	_, err := r.life.Delete(t.Context(), ownerOf(r.b), r.b.Name)
	require.EqualError(t, err, refusedLastOfAdmin, "A has no instance admin")
	_, err = r.life.DeleteByAdmin(t.Context(), r.admin, r.b.ID)
	require.EqualError(t, err, refusedLastOfAdmin)

	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.a.Owner)
	dbtest.User(t, r.sys, r.b.ID, principal.RoleOwner)
	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'test' WHERE org_id = $1 AND user_id = $2", r.b.ID, r.b.Owner)
	r.refused(t, refusedLastOfAdmin, "the membership in B is disabled")
	r.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1", r.b.ID)
	r.pending(t, r.b.ID, nil)
	r.refused(t, refusedNoOtherOwner, "B is deleted already")
	dbtest.User(t, r.sys, dbtest.Org(t, r.sys), principal.RoleOwner)
	r.refused(t, refusedLastOfAdmin, "a third organization has no instance admin")
	r.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL WHERE id = $1", r.b.ID)
	r.exec(t, "DELETE FROM organization WHERE id = $1", r.b.ID)
	r.refused(t, refusedLastOfAdmin, "B is gone")
}

// TestDeleteAdminBehindProvider: where a provider is required, an instance admin who
// is no owner manages the installation only with a verified domain. A binds that
// admin to B until its purge is over, whatever its state is.
func TestDeleteAdminBehindProvider(t *testing.T) {
	r := newLifeRig(t)
	role := func(user uuid.UUID, role string) {
		r.exec(t, "UPDATE membership SET role = $3 WHERE org_id = $1 AND user_id = $2", r.b.ID, user, role)
	}
	verified := func(org uuid.UUID, at string) {
		r.exec(t, `INSERT INTO org_domain (org_id, domain, token, verified_at) VALUES ($1, 'example.com', repeat('x', 43), `+at+`)
			ON CONFLICT (org_id, domain) DO UPDATE SET verified_at = excluded.verified_at`, org)
	}
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.a.Member)
	dbtest.User(t, r.sys, r.b.ID, principal.RoleOwner) // no instance admin
	r.exec(t, "UPDATE org_setting SET sso_enforced = true WHERE org_id = $1", r.b.ID)
	r.deletes(t, month, "an owner of B needs no provider")

	// One who can manage is enough, in whatever order the database finds them.
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.b.Admin)
	for _, touched := range [][]uuid.UUID{{r.b.Owner, r.b.Admin}, {r.b.Admin, r.b.Owner}} {
		for _, manager := range touched {
			for _, user := range touched {
				role(user, map[bool]string{true: principal.RoleOwner, false: principal.RoleAdmin}[user == manager])
				r.exec(t, "UPDATE users SET updated_at = now() WHERE id = $1", user)
			}
			r.deletes(t, month, "one of two admins can manage")
		}
	}
	role(r.b.Owner, principal.RoleAdmin)
	role(r.b.Admin, principal.RoleAdmin)

	r.refused(t, refusedLastOfAdmin, "both sign in through the provider only")
	for _, state := range []string{"active", "suspended", "pending_deletion"} {
		r.exec(t, "UPDATE organization SET state = $2, purge_after = CASE WHEN $2 = 'pending_deletion' THEN now() END WHERE id = $1", r.a.ID, state)
		require.NoError(t, r.life.system(t.Context(), func(tx pgx.Tx) error {
			remains, err := orgstate.AdminRemains(t.Context(), tx, uuid.Nil, r.a.ID)
			assert.False(t, remains, "A is %s", state)
			return err
		}))
	}
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
	verified(r.a.ID, "now()")
	r.refused(t, refusedLastOfAdmin, "A verified the domain")
	verified(r.a.ID, "NULL")
	verified(r.b.ID, "now()")
	r.deletes(t, month, "B verified the domain")
	verified(r.b.ID, "NULL")
	r.refused(t, refusedLastOfAdmin, "B lost the verification")
	r.exec(t, "UPDATE org_setting SET sso_enforced = false WHERE org_id = $1", r.b.ID)
	r.deletes(t, month, "or lets them in with a password")
}

// TestDeleteBothOrganizations: of two deletions at once, on two servers, that would
// leave no organization, or no instance admin with one, the first to ask for the
// installation passes and the other is refused.
func TestDeleteBothOrganizations(t *testing.T) {
	for name, c := range map[string]struct {
		admins, third bool
		refused       string
	}{
		"no instance admin":                      {false, false, refusedNoOtherOwner},
		"an instance admin in each":              {true, false, refusedNoOtherOwner},
		"an instance admin in each, and a third": {true, true, refusedLastOfAdmin},
	} {
		for _, bFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, B first: %t", name, bFirst), func(t *testing.T) {
				r := newLifeRig(t)
				r.exec(t, "UPDATE users SET instance_admin = $3 WHERE id IN ($1, $2)", r.a.Owner, r.b.Owner, c.admins)
				if c.third {
					dbtest.User(t, r.sys, dbtest.Org(t, r.sys), principal.RoleOwner)
				}
				first, second := r.a, r.b
				if bFirst {
					first, second = second, first
				}
				servers := []*Lifecycle{r.lifecycle(r.stores), r.lifecycle(r.stores)}
				errs := []chan error{make(chan error, 1), make(chan error, 1)}
				r.purging(t, func(pgx.Tx) error {
					for i, tn := range []dbtest.Tenant{first, second} {
						servers[i].holds = func(context.Context) ([]recordings.Window, error) { return nil, nil }
						go func() { _, err := servers[i].Delete(t.Context(), ownerOf(tn), tn.Name); errs[i] <- err }()
						r.waitLock(t, i+1)
					}
					return nil
				})
				assert.NoError(t, <-errs[0])
				assert.EqualError(t, <-errs[1], c.refused)
				assert.Contains(t, r.row(t, first.ID), "pending_deletion | ")
				assert.Contains(t, r.row(t, second.ID), "active | ")
			})
		}
	}
}

// purging runs do in a transaction that has the installation, as a deletion and each
// question of a purge.
func (r *lifeRig) purging(t *testing.T, do func(tx pgx.Tx) error) {
	t.Helper()
	require.NoError(t, r.life.system(t.Context(), func(tx pgx.Tx) error {
		if err := orgstate.LockInstallation(t.Context(), tx); err != nil {
			return err
		}
		return do(tx)
	}))
}

// TestRestoreDuringPurge: A is restored while the last question of the purge of B is
// asked, and no other organization is there. A restore takes only its own row and
// waits for no purge. Either the purge does not see it yet and deletes nothing, or it
// sees A active, and then A cannot be deleted again before the purge of B ends.
func TestRestoreDuringPurge(t *testing.T) {
	r := newLifeRig(t)
	r.exec(t, "UPDATE users SET instance_admin = false")
	restored, deleted := make(chan error, 1), make(chan error, 1)
	bothPending := func() {
		r.pending(t, r.a.ID, &r.a.Owner)
		r.pending(t, r.b.ID, &r.b.Owner)
	}

	bothPending()
	r.purging(t, func(tx pgx.Tx) error {
		require.NoError(t, r.life.system(t.Context(), func(held pgx.Tx) error { // keeps the restore under way
			if _, err := lockOrg(t.Context(), held, r.a.ID); err != nil {
				return err
			}
			go func() { restored <- r.life.Restore(t.Context(), ownerOf(r.a)) }()
			r.waitLock(t, 1)
			assert.EqualError(t, deletable(t.Context(), tx, r.b.ID), refusedNoOtherOwner, "the question comes first")
			return nil
		}))
		return nil
	})
	require.NoError(t, <-restored)
	assert.Contains(t, r.row(t, r.a.ID), "active | ")

	bothPending()
	r.purging(t, func(tx pgx.Tx) error {
		require.NoError(t, r.life.Restore(t.Context(), ownerOf(r.a)), "it does not wait for the purge")
		require.NoError(t, deletable(t.Context(), tx, r.b.ID), "the restore came first")
		go func() { _, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name); deleted <- err }()
		r.waitLock(t, 1)
		_, err := tx.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", r.b.ID)
		return err
	})
	assert.EqualError(t, <-deleted, refusedNoOtherOwner)
	assert.Contains(t, r.row(t, r.a.ID), "active | ")
}

// TestDeleteWithoutInstanceAdmin: the deletion of an organization that has no
// instance admin takes away nobody who manages the installation, so it is not
// refused for that, also when the only admin elsewhere is bound by the provider. One
// with an instance admin is, also when the membership is disabled. Without an owner
// elsewhere it is refused in any case (TestDeleteWithoutOtherOwner).
func TestDeleteWithoutInstanceAdmin(t *testing.T) {
	r := newLifeRig(t)
	r.exec(t, "UPDATE org_setting SET sso_enforced = true WHERE org_id = $1", r.b.ID)
	dbtest.User(t, r.sys, r.b.ID, principal.RoleOwner)
	r.exec(t, "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2", r.b.ID, r.b.Owner)
	r.deletes(t, month, "A has no instance admin")

	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.a.Member)
	r.refused(t, refusedLastOfAdmin, "A has one")
	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'test' WHERE org_id = $1 AND user_id = $2", r.a.ID, r.a.Member)
	r.refused(t, refusedLastOfAdmin, "A has one who is disabled")
}

// TestDeleteWithoutOtherOwner: the last organization that is not being deleted and has
// an enabled owner stays, with an instance admin or without one. A suspended other one
// is enough, one that waits for its purge is not, also when that began after the
// deletion: a purge asks again.
func TestDeleteWithoutOtherOwner(t *testing.T) {
	r := newLifeRig(t)
	r.exec(t, "UPDATE users SET instance_admin = false")
	_, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err, "nobody is an instance admin: the first one goes")
	_, err = r.life.Delete(t.Context(), ownerOf(r.b), r.b.Name)
	require.EqualError(t, err, refusedNoOtherOwner)
	assert.Equal(t, connect.CodeFailedPrecondition, connect.CodeOf(apperr.ToConnect(err)))

	purge := func() (err error) {
		r.purging(t, func(tx pgx.Tx) error { err = deletable(t.Context(), tx, r.a.ID); return nil })
		return err
	}
	require.NoError(t, purge(), "control: A waits for its purge, B is active")
	r.pending(t, r.b.ID, nil)
	require.EqualError(t, purge(), refusedNoOtherOwner, "B is being deleted meanwhile")
	r.exec(t, "UPDATE organization SET purge_started_at = now() WHERE id = $1", r.b.ID)
	require.EqualError(t, purge(), refusedNoOtherOwner, "the purge of B began")

	r.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL, purge_started_at = NULL, deleted_by = NULL")
	r.exec(t, "UPDATE organization SET state = 'suspended' WHERE id = $1", r.b.ID)
	_, err = r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err, "B is only suspended")
	r.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL, deleted_by = NULL")
	r.exec(t, "DELETE FROM organization WHERE id = $1", r.b.ID)
	for _, admin := range []bool{true, false} {
		r.exec(t, "UPDATE users SET instance_admin = $2 WHERE id = $1", r.a.Owner, admin)
		_, err = r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
		require.EqualError(t, err, refusedNoOtherOwner, "B is gone; an instance admin: %t", admin)
	}
}

// TestDeleteOthersWithoutOwner: another organization whose owner is only invited, is
// disabled or became an admin does not count, whoever else is in it.
func TestDeleteOthersWithoutOwner(t *testing.T) {
	r := newLifeRig(t)
	owner := func(set string) {
		r.exec(t, "UPDATE membership SET "+set+" WHERE org_id = $1 AND user_id = $2", r.b.ID, r.b.Owner)
	}
	r.deletes(t, month, "control: B has an owner")
	owner("disabled_at = now(), disabled_reason = 'test'")
	r.refused(t, refusedNoOtherOwner, "the owner of B is disabled")
	owner("disabled_at = NULL, disabled_reason = NULL, role = 'admin'")
	r.refused(t, refusedNoOtherOwner, "B has admins and members only")
	r.exec(t, "DELETE FROM membership WHERE org_id = $1", r.b.ID)
	r.exec(t, `INSERT INTO one_time_token (kind, token_hash, org_id, email, role, expires_at)
		VALUES ('invite', uuid_send(gen_random_uuid()), $1, 'owner@example.test', 'owner', now() + interval '7 days')`, r.b.ID)
	r.refused(t, refusedNoOtherOwner, "the owner of B is invited")
	dbtest.User(t, r.sys, r.b.ID, principal.RoleOwner)
	r.exec(t, "UPDATE users SET instance_admin = false")
	_, err := r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err, "control: an owner accepted")

	require.NoError(t, r.life.Restore(t.Context(), ownerOf(r.a)))
	r.exec(t, "UPDATE users SET password_hash = '' WHERE id IN (SELECT user_id FROM membership WHERE org_id = $1)", r.b.ID)
	r.exec(t, "UPDATE org_setting SET sso_enforced = true WHERE org_id = $1", r.b.ID)
	_, err = r.life.Delete(t.Context(), ownerOf(r.a), r.a.Name)
	require.NoError(t, err, "the provider binds the owner of B, who can still work there")
}
