package orgstate_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/orgstate"
)

// TestAdminRemainsIgnoresSupport: an instance admin whose only organization is a
// customer they support for a time does not remain to manage the installation, before
// and after the access expired; a membership of their own makes them remain.
func TestAdminRemainsIgnoresSupport(t *testing.T) {
	pool, _ := dbtest.New(t)
	sys := dbtest.SystemPool(t, pool)
	home, customer := dbtest.NewTenant(t, pool, "home"), dbtest.NewTenant(t, pool, "customer")
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	remains := func(exceptUser, exceptOrg uuid.UUID) (ok bool) {
		t.Helper()
		require.NoError(t, dbx.System(t.Context(), sys, dbx.ReasonInstance, func(tx pgx.Tx) (err error) {
			ok, err = orgstate.AdminRemains(t.Context(), tx, exceptUser, exceptOrg)
			return err
		}))
		return ok
	}
	exec("UPDATE users SET instance_admin = id = $1", home.Owner)
	support, request := dbtest.NewSupport(t, pool, customer)
	dbtest.GrantSupport(t, pool, request)

	require.True(t, remains(uuid.Nil, uuid.Nil), "the admin at home")
	assert.False(t, remains(home.Owner, uuid.Nil), "the account of the admin goes")
	assert.False(t, remains(uuid.Nil, home.ID), "the organization of the admin goes")
	exec("UPDATE membership SET created_at = now() - interval '1 hour', expires_at = now() - interval '1 second' WHERE user_id = $1", support)
	assert.False(t, remains(home.Owner, uuid.Nil), "after the access expired")

	exec("INSERT INTO membership (org_id, user_id, role) VALUES ($1, $2, 'member')", home.ID, support)
	assert.True(t, remains(home.Owner, uuid.Nil), "the same person as a member at home")
	assert.False(t, remains(home.Owner, home.ID), "without home")
}
