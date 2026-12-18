package migrations_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5/stdlib"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

// TestMigrations20: credential.kind accepts api_key and rejects other unknown
// kinds; 00320 goes down to 00281 dropping api_key rows and up again.
func TestMigrations20(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	insert := func(slot, kind string) error {
		_, err := pool.Exec(ctx, `INSERT INTO credential (org_id, resource_id, kind, ciphertext, key_id, slot)
			VALUES ($1, $2, $3, '\x00', 'k', $4)`, f.OrgID, f.ResourceID, kind, slot)
		return err
	}
	require.NoError(t, insert("primary", "password"))
	require.NoError(t, insert("agent_readonly", "api_key"))
	pgCode(t, insert("other", "bogus"), "23514")
	_, err := pool.Exec(ctx, "UPDATE credential SET kind = 'bogus' WHERE slot = 'primary'")
	pgCode(t, err, "23514")

	sqlDB := stdlib.OpenDBFromPool(owner)
	defer func() { _ = sqlDB.Close() }()
	p, err := goose.NewProvider(goose.DialectPostgres, sqlDB, migrations.FS)
	require.NoError(t, err)
	_, err = p.DownTo(ctx, 281)
	require.NoError(t, err)
	var n int
	require.NoError(t, pool.QueryRow(ctx, "SELECT count(*) FROM credential").Scan(&n))
	assert.Equal(t, 1, n, "the api_key row is gone")
	_, err = pool.Exec(ctx, "UPDATE credential SET kind = 'api_key' WHERE slot = 'primary'")
	pgCode(t, err, "23514")

	_, err = p.Up(ctx)
	require.NoError(t, err)
	_, err = pool.Exec(ctx, "UPDATE credential SET kind = 'api_key' WHERE slot = 'primary'")
	require.NoError(t, err)
}
