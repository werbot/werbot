package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigration00900: membership gains a nullable enabled_at, NULL for every
// existing member; down drops it and up adds it again.
func TestMigration00900(t *testing.T) {
	pool := ownerDB(t)
	ctx := context.Background()
	dbtest.Seed(t, pool)
	const col = `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'membership' AND column_name = 'enabled_at' AND is_nullable = 'YES' AND data_type = 'timestamp with time zone'`
	require.Equal(t, 1, count22(t, pool, col))

	pr := provider22(t, pool)
	_, err := pr.DownTo(ctx, 873)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, col))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, col))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM membership WHERE enabled_at IS NOT NULL"))
}
