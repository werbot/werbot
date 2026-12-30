package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationGatewayInstanceModules: 00462 adds gateway_instance.modules,
// empty by default, and goes down and up again.
func TestMigrationGatewayInstanceModules(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	var empty bool
	require.NoError(t, pool.QueryRow(ctx, `SELECT modules = '{}' FROM gateway_instance WHERE id = $1`, f.InstanceID).Scan(&empty))
	assert.True(t, empty, "default")
	_, err := pool.Exec(ctx, `UPDATE gateway_instance SET modules = '{moderation,pii}' WHERE id = $1`, f.InstanceID)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, `UPDATE gateway_instance SET modules = NULL WHERE id = $1`, f.InstanceID)
	pgCode(t, err, "23502")

	pr := provider22(t, owner)
	_, err = pr.DownTo(ctx, 461)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'gateway_instance' AND column_name = 'modules'`))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'gateway_instance' AND column_name = 'modules' AND is_nullable = 'NO'`))
}
