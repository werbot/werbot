package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationApprovalPolicyChat: 00540 gives approval_policy a not-null
// chat_approve that existing policies get as false; down drops it and up
// adds it again.
func TestMigrationApprovalPolicyChat(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	pr := provider22(t, owner)
	const col = `SELECT count(*) FROM information_schema.columns WHERE table_name = 'approval_policy'
		AND column_name = 'chat_approve' AND is_nullable = 'NO' AND data_type = 'boolean' AND column_default = 'false'`
	assert.Equal(t, 1, count22(t, pool, col))

	_, err := pr.DownTo(ctx, 521)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, col))
	var old uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO approval_policy (org_id, name, mode, resource_selector, requesters)
		VALUES ($1, 'old', 'manual', '{}', '{}') RETURNING id`, f.OrgID).Scan(&old))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, col))
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM approval_policy WHERE id = '`+old.String()+`'`),
		"positive control: the old policy survives")
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM approval_policy WHERE id = '`+old.String()+`' AND NOT chat_approve`),
		"an old policy does not allow chat approval")
}
