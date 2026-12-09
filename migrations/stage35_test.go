package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// insertSlotCredential stores a password credential of resource in slot with username.
func insertSlotCredential(pool *pgxpool.Pool, f dbtest.Fixture, resource uuid.UUID, slot, username string) error {
	_, err := pool.Exec(context.Background(), `INSERT INTO credential (org_id, resource_id, kind, ref, slot, username)
		VALUES ($1, $2, 'password', 'vault://main/kv/db#password', $3, $4)`, f.OrgID, resource, slot, username)
	return err
}

// TestMigrationCredentialSlotAdmin: 00620 adds the admin slot, which alone
// carries a login name; down deletes admin rows and restores the two-slot
// check without the username column.
func TestMigrationCredentialSlotAdmin(t *testing.T) {
	pool, _ := dbtest.New(t)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	res := dbtest.Resource(t, pool, f.OrgID, "admin", nil)
	pr := provider22(t, pool)

	_, err := pr.DownTo(ctx, 601)
	require.NoError(t, err)
	p3Cred := constraintDefs(t, pool, "credential")
	_, err = pr.Up(ctx)
	require.NoError(t, err)

	require.NoError(t, insertSlotCredential(pool, f, res, "admin", "wb_admin"))
	require.NoError(t, insertSlotCredential(pool, f, res, "primary", ""))
	other := dbtest.Resource(t, pool, f.OrgID, "other", nil)
	violates(t, insertSlotCredential(pool, f, other, "admin", ""), "23514", "credential_username_check")
	violates(t, insertSlotCredential(pool, f, other, "primary", "wb_admin"), "23514", "credential_username_check")
	violates(t, insertSlotCredential(pool, f, other, "x", ""), "23514", "credential_slot_check")

	_, err = pr.DownTo(ctx, 601)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM credential WHERE slot = 'admin'`), "down deletes admin rows")
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM credential WHERE resource_id = '`+res.String()+`'`), "primary stays")
	assert.Zero(t, count22(t, pool, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'credential' AND column_name = 'username'`), "down drops username")
	assert.Equal(t, p3Cred, constraintDefs(t, pool, "credential"), "stage 34 checks under their names")
	_, err = pool.Exec(ctx, `INSERT INTO credential (org_id, resource_id, kind, ref, slot)
		VALUES ($1, $2, 'password', 'vault://main/kv/db#password', 'admin')`, f.OrgID, other)
	violates(t, err, "23514", "credential_slot_check")

	_, err = pr.Up(ctx)
	require.NoError(t, err)
	require.NoError(t, insertSlotCredential(pool, f, other, "admin", "wb_admin"), "up again")
}
