package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// Both rule tables accept admin and still refuse an unknown class; down
// removes admin from their rows and deletes only admin-only rows.
func TestCommandRuleAdminClass(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	inserts := map[string]string{
		"command_rule": `INSERT INTO command_rule (org_id, name, subjects, resource_selector, classes, effect)
			VALUES ($1, $2, '{}', '{}', $3, 'deny')`,
		"command_class_rule": `INSERT INTO command_class_rule (org_id, pattern, classes) VALUES ($1, $2, $3)`,
	}
	for table, query := range inserts {
		insert := func(classes ...string) error {
			_, err := pool.Exec(ctx, query, f.OrgID, uuid.NewString(), classes)
			return err
		}
		require.NoError(t, insert("read", "admin"), table)
		require.NoError(t, insert("admin"), table)
		require.NoError(t, insert("write"), table)
		require.NoError(t, insert("discovery", "build"), table+": the track list")
		pgCode(t, insert("bogus"), "23514")
		pgCode(t, insert([]string{}...), "23514")
	}

	_, err := provider22(t, owner).DownTo(ctx, 1019)
	require.NoError(t, err)
	for table := range inserts {
		assert.Zero(t, count22(t, pool, "SELECT count(*) FROM "+table+" WHERE 'admin' = ANY(classes)"), table)
		assert.Equal(t, 3, count22(t, pool, "SELECT count(*) FROM "+table), table+": only the admin-only row is gone")
		assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM "+table+" WHERE classes = '{read}'"), table+": the other class stays")
		_, err := pool.Exec(ctx, inserts[table], f.OrgID, uuid.NewString(), []string{"admin"})
		assert.NoError(t, err, table+": down never restores the CHECK")
	}
}
