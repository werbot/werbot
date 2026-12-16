package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigration00480: one_time_token gains login_method and idp_id, NULL by
// default; down drops both and up adds them again.
func TestMigration00480(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	const cols = `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'one_time_token' AND column_name IN ('login_method', 'idp_id') AND is_nullable = 'YES'`

	assert.Equal(t, 2, count22(t, pool, cols))
	_, err := pool.Exec(ctx, `INSERT INTO one_time_token (token_hash, kind, expires_at) VALUES ('\x01', 'mfa_login', now())`)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM one_time_token WHERE login_method IS NULL AND idp_id IS NULL"))

	pr := provider22(t, pool)
	_, err = pr.DownTo(ctx, 462)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, cols))
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM one_time_token"), "tokens in flight stay")
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, count22(t, pool, cols))
}
