package dbtest_test

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// A copy has the rows of its original, and what changes in one stays there.
func TestCopy(t *testing.T) {
	pool, _ := dbtest.New(t)
	org := dbtest.Org(t, pool)
	names := func(p *pgxpool.Pool) (id, name string) {
		t.Helper()
		require.NoError(t, dbtest.SystemPool(t, p).QueryRow(t.Context(), "SELECT id, name FROM organization").Scan(&id, &name))
		return id, name
	}
	id, name := names(pool)
	require.Equal(t, org.String(), id)

	cp, url := dbtest.Copy(t, pool)
	assert.Equal(t, url, cp.Config().ConnString())
	copied, _ := names(cp)
	assert.Equal(t, id, copied)
	_, err := dbtest.SystemPool(t, cp).Exec(t.Context(), "UPDATE organization SET name = 'copy'")
	require.NoError(t, err)
	_, still := names(pool)
	assert.Equal(t, name, still)
}
