package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationOrgBlocked: blocked is a state beside the ones there were, and no
// other word becomes one. Down refuses while an organization is blocked and changes
// nothing then; a suspended one does not hold it up. B changes nothing of A.
func TestMigrationOrgBlocked(t *testing.T) {
	d := newRLSDB(t)
	sys, owner := dbtest.SystemPool(t, d.login), dbtest.OwnerPool(t, d.login)
	pr := provider22(t, owner)
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	set := func(state string) string {
		t.Helper()
		_, err := sys.Exec(t.Context(), "UPDATE organization SET state = $2 WHERE id = $1", a, state)
		return sqlState(err)
	}
	states := func() string {
		t.Helper()
		return one[string](t, sys, "SELECT string_agg(state, ' ' ORDER BY id = $1 DESC) FROM organization", a)
	}
	require.Empty(t, set("suspended"))
	_, err := pr.DownTo(t.Context(), 939)
	require.NoError(t, err, "nobody is blocked")
	assert.Equal(t, "23514", set("blocked"), "the old states")
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Equal(t, "suspended active", states())
	assert.Equal(t, 1, count22(t, owner, "SELECT count(*) FROM pg_constraint WHERE conrelid = 'organization'::regclass AND contype = 'c' AND conname LIKE 'organization_state%'"))

	n, err := d.inOrg(t, b, uuid.Nil, "UPDATE organization SET state = 'blocked' WHERE id = $1", a)
	require.NoError(t, err)
	assert.Zero(t, n, "B")
	require.Empty(t, set("blocked"))
	assert.Equal(t, "23514", set("x"))
	assert.Equal(t, "23514", set("pending_deletion"), "without a date of the purge")
	_, err = sys.Exec(t.Context(), "UPDATE organization SET purge_after = now() WHERE id = $1", a)
	assert.Equal(t, "23514", sqlState(err), "a date without a deletion")

	_, err = pr.DownTo(t.Context(), 939)
	require.ErrorContains(t, err, "blocked organizations exist; resume or suspend them before downgrade")
	assert.Equal(t, "blocked active", states())
	assert.Empty(t, set("blocked"), "the constraint has not changed")
	require.Empty(t, set("active"))
	_, err = pr.DownTo(t.Context(), 939)
	require.NoError(t, err)
	_, err = pr.Up(t.Context())
	require.NoError(t, err)
	assert.Empty(t, set("blocked"))
}
