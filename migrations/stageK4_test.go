package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/migrations"
)

const parentColumn = "SELECT count(*) FROM information_schema.columns WHERE table_name = 'session' AND column_name = 'parent_id' AND is_nullable = 'YES'"

// TestMigrationSessionParent: 01060 links a child session to its parent: the
// parent must exist and takes its children with it; down drops the link and
// keeps the sessions.
func TestMigrationSessionParent(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	parent, sibling := f.StartSession(t, pool, f.MemberID), f.StartSession(t, pool, f.MemberID)
	child := func(of uuid.UUID) error {
		_, err := pool.Exec(ctx, "UPDATE session SET parent_id = $2 WHERE id = $1", f.StartSession(t, pool, f.MemberID), of)
		return err
	}
	require.NoError(t, child(parent), "positive control")
	require.NoError(t, child(parent), "a second child")
	require.NoError(t, child(sibling))
	pgCode(t, child(uuid.New()), "23503")
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM pg_indexes WHERE indexname = 'session_parent_id_idx' AND indexdef LIKE '%WHERE (parent_id IS NOT NULL)'"))

	_, err := pool.Exec(ctx, "DELETE FROM session WHERE id = $1", parent)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM session WHERE parent_id IS NOT NULL"), "the children go with their parent only")
	left := count22(t, pool, "SELECT count(*) FROM session")

	p := provider22(t, pool)
	_, err = p.DownTo(ctx, 1059)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, parentColumn))
	assert.Equal(t, left, count22(t, pool, "SELECT count(*) FROM session"), "down keeps the sessions")

	_, err = p.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, parentColumn), "up again")
}

// 01060 is a no-op on a database that already has the column and its index.
func TestMigrationSessionParentRepeat(t *testing.T) {
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dbtest.Empty(t))
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	sqlDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = sqlDB.Close() })
	require.NoError(t, db.Migrate(ctx, sqlDB, subset(t, func(v int) bool { return v < 1060 })))
	require.Zero(t, count22(t, pool, parentColumn), "positive control: not there yet")
	_, err = pool.Exec(ctx, `ALTER TABLE session ADD COLUMN parent_id uuid NULL REFERENCES session(id) ON DELETE CASCADE;
		CREATE INDEX session_parent_id_idx ON session (parent_id) WHERE parent_id IS NOT NULL`)
	require.NoError(t, err)

	require.NoError(t, db.Migrate(ctx, sqlDB, migrations.FS))
	assert.Equal(t, 1, count22(t, pool, parentColumn))
}

const checkColumns = "SELECT count(*) FROM information_schema.columns WHERE table_name = 'resource_health' AND column_name IN ('warnings', 'version') AND is_nullable = 'NO'"

// TestMigrationResourceHealthCheck: 01062 adds the warnings and the version of
// a resource check; a row written without them reads as empty; down drops both
// and keeps the rows.
func TestMigrationResourceHealthCheck(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)

	_, err := pool.Exec(ctx, `INSERT INTO resource_health (resource_id, gateway_instance_id, org_id, ok, checked_at)
		VALUES ($1, $2, $3, true, now())`, f.ResourceID, f.InstanceID, f.OrgID)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM resource_health WHERE warnings = '{}' AND version = ''"))

	p := provider22(t, pool)
	_, err = p.DownTo(ctx, 1061)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, checkColumns))
	assert.Equal(t, 1, count22(t, pool, "SELECT count(*) FROM resource_health"), "down keeps the rows")

	_, err = p.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 2, count22(t, pool, checkColumns), "up again")
}
