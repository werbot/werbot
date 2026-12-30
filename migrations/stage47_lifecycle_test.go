package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationOrgLifecycle: organizations are active after the upgrade; a date
// of the purge belongs to a deleted one and nothing else, and its purge begins
// only then. The account that deleted it can go. B changes nothing of A. Down
// refuses while an organization is not active and changes nothing then.
func TestMigrationOrgLifecycle(t *testing.T) {
	d := newRLSDB(t)
	sys, owner := dbtest.SystemPool(t, d.login), dbtest.OwnerPool(t, d.login)
	pr := provider22(t, owner)
	_, err := pr.DownTo(t.Context(), 863)
	require.NoError(t, err, "every organization is active")
	const columns = "SELECT count(*) FROM information_schema.columns WHERE table_name = 'organization' AND column_name IN ('state', 'purge_after', 'deleted_by', 'purge_started_at')"
	assert.Zero(t, count22(t, owner, columns))
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	alice := dbtest.User(t, sys, a, "owner")
	_, err = pr.Up(t.Context())
	require.NoError(t, err)

	row := func(org uuid.UUID) string {
		t.Helper()
		return one[string](t, sys, "SELECT concat_ws(' ', state, purge_after IS NOT NULL, deleted_by, purge_started_at IS NOT NULL) FROM organization WHERE id = $1", org)
	}
	assert.Equal(t, "active f f", row(a))
	set := func(set string, args ...any) string {
		t.Helper()
		_, err := sys.Exec(t.Context(), "UPDATE organization SET "+set+" WHERE id = $1", append([]any{a}, args...)...)
		return sqlState(err)
	}
	for _, bad := range []string{"state = 'deleted'", "state = 'pending_deletion'", "purge_after = now()", "purge_started_at = now()",
		"state = 'suspended', purge_after = now()", "state = 'suspended', purge_started_at = now()"} {
		assert.Equal(t, "23514", set(bad), bad)
	}
	n, err := d.inOrg(t, b, uuid.Nil, "UPDATE organization SET state = 'suspended' WHERE id = $1", a)
	require.NoError(t, err)
	assert.Zero(t, n, "B")
	refused := func(state string) {
		t.Helper()
		_, err := pr.DownTo(t.Context(), 863)
		require.ErrorContains(t, err, "suspended or deleted organizations exist", state)
		assert.Contains(t, row(a), state, "nothing changed")
	}
	require.Empty(t, set("state = 'suspended'"))
	refused("suspended")
	require.Empty(t, set("state = 'pending_deletion', purge_after = now(), deleted_by = $2", alice))
	refused("pending_deletion t " + alice.String())
	require.Empty(t, set("purge_started_at = now()"))
	assert.Equal(t, "23514", set("state = 'active', purge_after = NULL"), "no way back once the purge began")

	_, err = sys.Exec(t.Context(), "DELETE FROM users WHERE id = $1", alice)
	require.NoError(t, err)
	assert.Equal(t, "pending_deletion t t", row(a))
	assert.Equal(t, "active f f", row(b))
	require.Empty(t, set("state = 'active', purge_after = NULL, purge_started_at = NULL"))
	_, err = pr.DownTo(t.Context(), 863)
	require.NoError(t, err)
	assert.Zero(t, count22(t, owner, columns))
}

// TestSessionForeignKeyIndexes: deleting an account, a gateway, an instance or a
// tool call finds its sessions by an index; the plan is that of the statement a
// foreign key ON DELETE SET NULL runs.
func TestSessionForeignKeyIndexes(t *testing.T) {
	pool := rowsPool(t, ownerDB(t))
	for column, index := range map[string]string{"user_id": "session_user_idx", "gateway_id": "session_gateway_idx",
		"gateway_instance_id": "session_instance_idx", "tool_call_id": "session_tool_call_idx"} {
		var plan string
		require.NoError(t, pgx.BeginFunc(t.Context(), pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(t.Context(), "SET LOCAL enable_seqscan = off"); err != nil {
				return err
			}
			return tx.QueryRow(t.Context(), "EXPLAIN (FORMAT JSON) UPDATE ONLY session SET "+column+" = NULL WHERE '"+uuid.NewString()+"' = "+column).Scan(&plan)
		}))
		assert.Contains(t, plan, index)
		assert.Contains(t, plan, `"Index Cond": "(`+column+" = ")
	}
}
