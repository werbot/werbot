package werbottest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestPurgeOfModuleTable: the purge of A empties a table of a module that has the
// policies of an organization table, and leaves the rows of B.
func TestPurgeOfModuleTable(t *testing.T) {
	pool := DB(t)
	system := dbtest.SystemPool(t, pool)
	a, b := NewFullTenant(t, pool, "a"), NewFullTenant(t, pool, "b")
	_, err := dbtest.OwnerPool(t, pool).Exec(t.Context(), "CREATE TABLE ee_purge (org_id uuid); SELECT werbot_org_rls('ee_purge')")
	require.NoError(t, err)
	_, err = system.Exec(t.Context(), "INSERT INTO ee_purge VALUES ($1), ($1), ($2)", a.ID, b.ID)
	require.NoError(t, err)

	PurgeTables(t, pool, a.ID)
	var left []string
	require.NoError(t, system.QueryRow(t.Context(), "SELECT array_agg(org_id::text) FROM ee_purge").Scan(&left))
	assert.Equal(t, []string{b.ID.String()}, left)
}
