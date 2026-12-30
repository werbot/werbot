package migrations_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationApprovalTicket: 00560 gives approval a nullable ticket key
// checked by its shape; down drops it and up adds it again.
func TestMigrationApprovalTicket(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	pr := provider22(t, owner)
	const col = `SELECT count(*) FROM information_schema.columns WHERE table_name = 'approval'
		AND column_name = 'ticket' AND is_nullable = 'YES' AND data_type = 'text'`
	insert := func(ticket *string) error {
		_, err := pool.Exec(ctx, `INSERT INTO approval (org_id, kind, requester_user_id, status, expires_at, ticket)
			VALUES ($1, 'access', $2, 'pending', now() + interval '1 hour', $3)`, f.OrgID, f.MemberID, ticket)
		return err
	}
	assert.Equal(t, 1, count22(t, pool, col))

	require.NoError(t, insert(nil), "no ticket")
	require.NoError(t, insert(new("OPS-12")), "jira key")
	require.NoError(t, insert(new("CHG0030001")), "servicenow number")
	violates(t, insert(new("OPS 12")), "23514", "approval_ticket_check")
	violates(t, insert(new("")), "23514", "approval_ticket_check")
	assert.Equal(t, 2, count22(t, pool, `SELECT count(*) FROM approval WHERE ticket IS NOT NULL`))

	_, err := pr.DownTo(ctx, 540)
	require.NoError(t, err)
	assert.Zero(t, count22(t, pool, col))
	assert.Equal(t, 3, count22(t, pool, `SELECT count(*) FROM approval`), "approvals survive down")
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, count22(t, pool, col))
	assert.Equal(t, 3, count22(t, pool, `SELECT count(*) FROM approval WHERE ticket IS NULL`), "old approvals have no ticket")
}
