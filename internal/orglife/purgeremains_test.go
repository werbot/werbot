package orglife

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// nobodyManages makes an installation without instance admins, as an old one can be: the
// question for the last of them then stops no purge.
func (r *purgerRig) nobodyManages(t *testing.T) {
	t.Helper()
	r.exec(t, "UPDATE users SET instance_admin = false")
}

// TestPurgeKeepsAnOrganization: with all organizations under deletion at once none is
// purged. When one is restored the other one goes with its next date.
func TestPurgeKeepsAnOrganization(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.nobodyManages(t)
	r.due(t, r.b)
	ofA, ofB := r.rig.named(t, r.a.ID), r.rig.named(t, r.b.ID)
	require.False(t, r.run(t))
	r.requireUntouched(t, ofA, "all are being deleted")
	assert.Equal(t, ofB, r.rig.named(t, r.b.ID))
	assert.Equal(t, []string{blocked + "no_other_owner"}, r.events(t))
	assert.Equal(t, 24, r.left(t))
	assert.Equal(t, 2, one[int](t, r.rig, "SELECT count(*) FROM organization WHERE purge_started_at IS NULL"))

	r.exec(t, "UPDATE organization SET state = 'active', purge_after = NULL WHERE id = $1", r.b.ID)
	others := r.others(t)
	require.False(t, r.run(t), "the date has not come")
	require.False(t, r.gone(t))
	r.later(t, day)
	require.False(t, r.run(t))
	r.requirePurged(t)
	assert.Equal(t, others, r.others(t))
}

// TestPurgeKeepsAnOwner: another organization whose owner is only invited, or disabled, is
// not enough: nobody could sign in to it.
func TestPurgeKeepsAnOwner(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.nobodyManages(t)
	r.exec(t, "UPDATE membership SET disabled_at = now(), disabled_reason = 'admin' WHERE org_id = $1 AND role = 'owner'", r.b.ID)
	r.exec(t, "INSERT INTO organization (name) VALUES ('invited')")
	before := r.rig.named(t, r.a.ID)
	require.False(t, r.run(t))
	r.requireUntouched(t, before, "no owner")
	assert.Equal(t, []string{blocked + "no_other_owner"}, r.events(t))
	r.exec(t, "UPDATE membership SET disabled_at = NULL, disabled_reason = NULL WHERE org_id = $1", r.b.ID)
	r.later(t, day)
	require.False(t, r.run(t))
	r.requirePurged(t)
}

// TestPurgeOrderWithDeletion: whoever deletes the other organization during the last step
// waits for it, and then finds that it is the only one.
func TestPurgeOrderWithDeletion(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	r.nobodyManages(t)
	answer := make(chan error, 1)
	accounts := r.purger.deps.DeleteAccounts
	r.purger.deps.DeleteAccounts = func(ctx context.Context, tx pgx.Tx, users []uuid.UUID) (int, error) {
		go func() {
			answer <- dbx.System(t.Context(), r.pool, dbx.ReasonPurge, func(tx pgx.Tx) error {
				if err := orgstate.LockInstallation(t.Context(), tx); err != nil {
					return err
				}
				return deletable(t.Context(), tx, r.b.ID)
			})
		}()
		r.waitLock(t, 1)
		return accounts(ctx, tx, users)
	}
	require.False(t, r.run(t))
	r.requirePurged(t)
	require.ErrorIs(t, <-answer, errNoOtherOwner)
}

// TestPurgeKeepsAnAccount: the last step does not commit when no account would be left,
// whatever was asked before it: nobody could manage the installation without one.
func TestPurgeKeepsAnAccount(t *testing.T) {
	t.Parallel()
	r := newPurgerRig(t)
	accounts := r.purger.deps.DeleteAccounts
	r.purger.deps.DeleteAccounts = func(ctx context.Context, tx pgx.Tx, _ []uuid.UUID) (int, error) {
		tag, err := tx.Exec(ctx, "DELETE FROM users")
		return int(tag.RowsAffected()), err
	}
	users, b := one[int](t, r.rig, "SELECT count(*) FROM users"), r.rig.named(t, r.b.ID)
	require.False(t, r.run(t))
	require.False(t, r.gone(t))
	assert.Equal(t, users, one[int](t, r.rig, "SELECT count(*) FROM users"))
	assert.Equal(t, b, r.rig.named(t, r.b.ID))
	assert.Equal(t, []string{blocked + "last_account"}, r.events(t))
	assert.Equal(t, 24, r.left(t))
	assert.Contains(t, r.log.String(), "no account would be left in the installation")

	r.purger.deps.DeleteAccounts = accounts
	r.later(t, day)
	require.False(t, r.run(t))
	r.requirePurged(t)
}
