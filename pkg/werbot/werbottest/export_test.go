package werbottest

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestExportOfModuleTable: a module sees what an export does with its columns:
// an undecided one is named and stays out of the rows, which are those of one
// organization only.
func TestExportOfModuleTable(t *testing.T) {
	pool := DB(t)
	system := dbtest.SystemPool(t, pool)
	a, b := dbtest.NewTenant(t, system, "a"), dbtest.NewTenant(t, system, "b")
	_, err := dbtest.OwnerPool(t, pool).Exec(context.Background(), `CREATE TABLE ee_export (org_id uuid, note text, api_password text);
		SELECT werbot_org_rls('ee_export')`)
	require.NoError(t, err)
	_, err = system.Exec(context.Background(), "INSERT INTO ee_export VALUES ($1, 'note of a', 'leak-1'), ($2, 'note of b', 'leak-2')", a.ID, b.ID)
	require.NoError(t, err)

	columns, stale := ExportColumns(t, pool)
	i := slices.IndexFunc(columns, func(c ExportColumn) bool { return c.String() == "ee_export.api_password" })
	require.GreaterOrEqual(t, i, 0)
	assert.True(t, columns[i].Undecided)
	assert.False(t, columns[i].Exported)
	for _, name := range stale {
		assert.Regexp(t, "^ee_", name, "the core has the columns of its own decisions")
	}

	rows := ExportRows(t, pool, a.ID)
	assert.JSONEq(t, `{"org_id": "`+a.ID.String()+`", "note": "note of a"}`, rows["ee_export"])
	assert.Contains(t, rows["team"], a.Name)
	for table, row := range rows {
		assert.NotContains(t, row, b.ID.String(), table)
	}
	assert.Contains(t, ExportRows(t, pool, b.ID)["ee_export"], "note of b", "control")
}
