package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationEmailVerified: users gain a nullable email_verified_at that
// no existing user has (no backfill); down drops it and up adds it again.
func TestMigrationEmailVerified(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	dbtest.Seed(t, pool)
	const col = `SELECT count(*) FROM information_schema.columns WHERE table_name = 'users'
		AND column_name = 'email_verified_at' AND is_nullable = 'YES' AND data_type = 'timestamp with time zone'`
	assert.Equal(t, 1, count22(t, pool, col))
	assert.Positive(t, count22(t, pool, "SELECT count(*) FROM users"), "positive control: seeded users exist")
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM users WHERE email_verified_at IS NOT NULL"))

	pr := provider22(t, owner)
	_, err := pr.DownTo(ctx, 520)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, col))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, col))
}
