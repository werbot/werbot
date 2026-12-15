package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigration00740: membership gains a nullable sessions_revoked_at, NULL
// for every existing member; down drops it and up adds it again.
func TestMigration00740(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	dbtest.Seed(t, pool)
	const col = `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'membership' AND column_name = 'sessions_revoked_at' AND is_nullable = 'YES' AND data_type = 'timestamp with time zone'`
	assert.Equal(t, 1, count22(t, pool, col))
	assert.Zero(t, count22(t, pool, "SELECT count(*) FROM membership WHERE sessions_revoked_at IS NOT NULL"))

	pr := provider22(t, pool)
	_, err := pr.DownTo(ctx, 721)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, col))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, col))
}
