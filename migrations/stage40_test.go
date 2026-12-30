package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
)

// TestMigrationApprovalRisk: 00720 gives approval a risk of 0–100 and
// approval_policy an auto condition of 1–1024 bytes, manual policies without
// a module rule only; old rows get NULL; down removes both and up adds them
// again.
func TestMigrationApprovalRisk(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	pr := provider22(t, owner)
	const (
		cols = `SELECT count(*) FROM information_schema.columns WHERE (table_name = 'approval' AND column_name = 'risk')
			OR (table_name = 'approval_policy' AND column_name = 'auto_condition')`
		checks = `SELECT count(*) FROM pg_constraint WHERE conname IN ('approval_risk_check', 'approval_policy_auto_condition_check',
			'approval_policy_auto_condition_manual', 'approval_policy_auto_condition_rule')`
	)
	schema := func() []int { return []int{count22(t, pool, cols), count22(t, pool, checks)} }

	_, err := pr.DownTo(ctx, 700)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 0}, schema())
	var approval, policy uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO approval (org_id, kind, requester_user_id, status, expires_at)
		VALUES ($1, 'access', $2, 'pending', now() + interval '1 hour') RETURNING id`, f.OrgID, f.MemberID).Scan(&approval))
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO approval_policy (org_id, name, mode, resource_selector, requesters)
		VALUES ($1, 'old', 'manual', '{}', '{}') RETURNING id`, f.OrgID).Scan(&policy))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, []int{2, 4}, schema())
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM approval WHERE id = '`+approval.String()+`' AND risk IS NULL`), "old approval without risk")
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM approval_policy WHERE id = '`+policy.String()+`' AND auto_condition IS NULL`),
		"old policy without condition")

	t.Run("risk", func(t *testing.T) {
		risk := func(v int) error {
			_, err := pool.Exec(ctx, `UPDATE approval SET risk = $1 WHERE id = $2`, v, approval)
			return err
		}
		require.NoError(t, risk(0))
		require.NoError(t, risk(100))
		violates(t, risk(101), "23514", "approval_risk_check")
		violates(t, risk(-1), "23514", "approval_risk_check")
	})

	t.Run("auto condition", func(t *testing.T) {
		pol := func(name, mode, rule, cond string) error {
			_, err := pool.Exec(ctx, `INSERT INTO approval_policy (org_id, name, mode, resource_selector, requesters, rule, auto_condition)
				VALUES ($1, $2, $3, '{}', '{}', NULLIF($4, ''), $5)`, f.OrgID, name, mode, rule, cond)
			return err
		}
		require.NoError(t, pol("cond", "manual", "", "context.risk < 30"))
		require.NoError(t, pol("max", "manual", "", strings.Repeat("x", 1024)))
		violates(t, pol("auto", "auto", "", "true"), "23514", "approval_policy_auto_condition_manual")
		violates(t, pol("ruled", "manual", "chain", "true"), "23514", "approval_policy_auto_condition_rule")
		violates(t, pol("empty", "manual", "", ""), "23514", "approval_policy_auto_condition_check")
		violates(t, pol("long", "manual", "", strings.Repeat("x", 1025)), "23514", "approval_policy_auto_condition_check")
		violates(t, pol("long-utf8", "manual", "", strings.Repeat("é", 513)), "23514", "approval_policy_auto_condition_check")
		_, err := pool.Exec(ctx, `UPDATE approval_policy SET mode = 'auto' WHERE name = 'cond' AND org_id = $1`, f.OrgID)
		violates(t, err, "23514", "approval_policy_auto_condition_manual")
		_, err = pool.Exec(ctx, `UPDATE approval_policy SET rule = 'chain' WHERE name = 'cond' AND org_id = $1`, f.OrgID)
		violates(t, err, "23514", "approval_policy_auto_condition_rule")
	})

	_, err = pr.DownTo(ctx, 700)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 0}, schema())
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, []int{2, 4}, schema())
}
