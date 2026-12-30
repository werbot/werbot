package migrations_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationOrgExportReplaced: an export is replaced only by one of its own
// organization, and neither a row nor the organization is kept from deletion by it.
func TestMigrationOrgExportReplaced(t *testing.T) {
	d := newRLSDB(t)
	sys := dbtest.SystemPool(t, d.login)
	a, b := dbtest.Org(t, sys), dbtest.Org(t, sys)
	old, next, ofB := uuid.New(), uuid.New(), uuid.New()
	exec := func(in uuid.UUID, sql string, args ...any) string {
		t.Helper()
		_, err := d.inOrg(t, in, uuid.Nil, sql, args...)
		return sqlState(err)
	}
	const insert = "INSERT INTO org_export (org_id, id, status) VALUES ($1, $2, 'expired')"
	const replace = "UPDATE org_export SET replaced_by = $3 WHERE org_id = $1 AND id = $2"
	require.Empty(t, exec(a, insert, a, old)+exec(a, insert, a, next)+exec(b, insert, b, ofB))
	assert.Equal(t, "23503", exec(a, replace, a, old, ofB))
	assert.Empty(t, exec(a, replace, a, old, next))
	assert.Empty(t, exec(a, "DELETE FROM org_export WHERE org_id = $1 AND id = $2", a, next))
	assert.Equal(t, "", one[string](t, sys, "SELECT coalesce(replaced_by::text, '') FROM org_export WHERE id = $1", old), "the row stays")

	require.Empty(t, exec(a, insert, a, next)+exec(a, replace, a, old, next))
	_, err := sys.Exec(t.Context(), "DELETE FROM organization WHERE id = $1", a)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, sys, "SELECT count(*) FROM org_export"), "that of B")
}
