package orglife

import (
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// TestDeleteWithSupport: an organization is not that of an instance admin because one
// supports it for a time, so its deletion takes away nobody who manages the installation.
func TestDeleteWithSupport(t *testing.T) {
	r := newLifeRig(t)
	// Nobody manages the installation from B: its admin signs in through the provider only.
	dbtest.User(t, r.sys, r.b.ID, principal.RoleOwner)
	r.exec(t, "UPDATE membership SET role = 'admin' WHERE org_id = $1 AND user_id = $2", r.b.ID, r.b.Owner)
	r.exec(t, "UPDATE org_setting SET sso_enforced = true WHERE org_id = $1", r.b.ID)
	r.exec(t, "UPDATE users SET instance_admin = true WHERE id = $1", r.a.Member)
	r.refused(t, refusedLastOfAdmin, "a member of A manages the installation")

	r.exec(t, "UPDATE users SET instance_admin = false WHERE id = $1", r.a.Member)
	_, request := dbtest.NewSupport(t, r.pool, r.a)
	dbtest.GrantSupport(t, r.pool, request)
	dbtest.Unchanged(t, r.pool, r.b.ID)
	r.deletes(t, month, "support of A does not")
}

// TestDeleteEndsSupport: each way to delete A has the accounts of the support locked
// before A, and ends the support access in its transaction, with A locked and everybody
// still signed in. When either fails A stays as it was, and support with it. A change of
// the state that is no deletion asks nothing of it.
func TestDeleteEndsSupport(t *testing.T) {
	r := newLifeRig(t)
	lost, fail := errors.New("lost"), ""
	r.support.on = func(tx pgx.Tx, call string) error {
		_, err := r.sys.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR UPDATE NOWAIT", r.a.ID)
		assert.Equal(t, call == "end", err != nil, "%s: A is locked: %v", call, err)
		_, err = r.sys.Exec(t.Context(), "SELECT FROM installation FOR UPDATE NOWAIT")
		assert.ErrorContains(t, err, "55P03", "the installation is locked first")
		if call == "end" {
			var signedIn int
			require.NoError(t, tx.QueryRow(t.Context(), "SELECT count(*) FROM user_session WHERE org_id = $1", r.a.ID).Scan(&signedIn))
			assert.Equal(t, 1, signedIn, "before the sign-out")
		}
		if _, err := tx.Exec(t.Context(), "UPDATE organization SET name = name || $2 WHERE id = $1", r.b.ID, "!"); err != nil {
			return err
		}
		if call == fail {
			return lost
		}
		return nil
	}
	before, name := r.row(t, r.a.ID), "SELECT name FROM organization WHERE id = $1"
	for _, fail = range []string{"lock", "end"} {
		for way, del := range r.ways(t) {
			_, err := del()
			require.ErrorIs(t, err, lost, "%s: %s", way, fail)
			assert.Equal(t, before, r.row(t, r.a.ID), "%s: %s", way, fail)
			assert.Equal(t, r.b.Name, one[string](t, r.rig, name, r.b.ID), "%s: %s: in one transaction", way, fail)
		}
	}
	fail = ""
	id := r.a.ID.String()
	for way, del := range r.ways(t) {
		r.support.calls = nil
		_, err := del()
		require.NoError(t, err, way)
		assert.Equal(t, []string{"lock " + id, "end " + id}, r.support.calls, way)
		require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
		r.signIn(t, r.a)
	}
	assert.Equal(t, r.b.Name+"!!!!", one[string](t, r.rig, name, r.b.ID), "control: it is stored with a deletion")

	r.support.calls = nil
	require.NoError(t, r.life.Suspend(t.Context(), r.admin, r.a.ID))
	require.NoError(t, r.life.Resume(t.Context(), r.admin, r.a.ID))
	r.pending(t, r.a.ID, &r.a.Owner)
	require.NoError(t, r.life.Restore(t.Context(), ownerOf(r.a)))
	assert.Empty(t, r.support.calls)
}
