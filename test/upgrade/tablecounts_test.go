//go:build !upgrade

package upgrade

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestTableCounts: every table of schema public counts its rows, a name that
// needs quoting included; goose_db_version and the River tables are left out.
func TestTableCounts(t *testing.T) {
	db, _ := dbtest.New(t)
	_, err := dbtest.OwnerPool(t, db).Exec(t.Context(), `CREATE TABLE public."Probe Rows" (x int); INSERT INTO public."Probe Rows" VALUES (1), (2)`)
	require.NoError(t, err)

	counts, err := TableCounts(t.Context(), db)
	require.NoError(t, err)
	assert.Equal(t, int64(2), counts["Probe Rows"])
	assert.Equal(t, int64(1), counts["installation"], "migration 00460 inserts the installation row")
	for _, table := range []string{"organization", "resource", "recording"} { // an over-broad exclusion drops ordinary tables
		assert.Contains(t, counts, table)
	}
	for name := range counts {
		assert.NotContains(t, name, "goose_db_version")
		assert.NotRegexp(t, `^river_`, name)
	}
}
