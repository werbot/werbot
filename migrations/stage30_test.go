package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// violates asserts err is a Postgres error with code raised by constraint.
func violates(t *testing.T, err error, code, constraint string) {
	t.Helper()
	var e *pgconn.PgError
	require.ErrorAs(t, err, &e)
	assert.Equal(t, code, e.Code)
	assert.Equal(t, constraint, e.ConstraintName)
}

// TestMigrationApprovalVote: 00520 gives approval_policy a rule (manual
// policies only) and an (id, org_id) key; approval gains step, rule,
// rule_snapshot and step_deadline, old rows land on step 0 without a rule;
// approval_vote and approval_approver check their values, go with their
// approval and organization; down removes all of it and up adds it again.
func TestMigrationApprovalVote(t *testing.T) {
	owner := ownerDB(t)
	pool := rowsPool(t, owner)
	ctx := context.Background()
	f := dbtest.Seed(t, pool)
	pr := provider22(t, owner)
	const (
		cols = `SELECT count(*) FROM information_schema.columns WHERE (table_name = 'approval'
			AND column_name IN ('step', 'rule', 'rule_snapshot', 'step_deadline'))
			OR (table_name = 'approval_policy' AND column_name = 'rule')`
		tables = `SELECT count(*) FROM information_schema.tables WHERE table_name IN ('approval_vote', 'approval_approver')`
		keys   = `SELECT count(*) FROM pg_constraint WHERE conname IN ('approval_policy_id_org_key', 'approval_policy_rule_manual')`
		index  = `SELECT count(*) FROM pg_indexes WHERE indexname IN ('approval_step_deadline_idx', 'approval_approver_member_idx')`
	)
	schema := func() []int {
		return []int{count22(t, pool, cols), count22(t, pool, tables), count22(t, pool, keys), count22(t, pool, index)}
	}

	_, err := pr.DownTo(ctx, 500)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 0, 0, 0}, schema())
	var old uuid.UUID
	require.NoError(t, pool.QueryRow(ctx, `INSERT INTO approval (org_id, kind, requester_user_id, status, expires_at)
		VALUES ($1, 'access', $2, 'pending', now() + interval '1 hour') RETURNING id`, f.OrgID, f.MemberID).Scan(&old))
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, []int{5, 2, 2, 2}, schema())
	assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM approval WHERE id = '`+old.String()+`'
		AND step = 0 AND rule IS NULL AND rule_snapshot IS NULL AND step_deadline IS NULL`), "old approval on step 0 without a rule")

	t.Run("policy rule", func(t *testing.T) {
		policy := func(name, mode, rule string) error {
			_, err := pool.Exec(ctx, `INSERT INTO approval_policy (org_id, name, mode, resource_selector, requesters, rule)
				VALUES ($1, $2, $3, '{}', '{}', NULLIF($4, ''))`, f.OrgID, name, mode, rule)
			return err
		}
		require.NoError(t, policy("chain", "manual", "chain"))
		require.NoError(t, policy("auto", "auto", ""))
		violates(t, policy("bad", "manual", "Chain!"), "23514", "approval_policy_rule_check")
		violates(t, policy("auto-rule", "auto", "chain"), "23514", "approval_policy_rule_manual")
		_, err := pool.Exec(ctx, "UPDATE approval_policy SET mode = 'auto' WHERE name = 'chain' AND org_id = $1", f.OrgID)
		violates(t, err, "23514", "approval_policy_rule_manual")
	})

	t.Run("approval rule", func(t *testing.T) {
		approval := func(step int, rule, snapshot string) error {
			_, err := pool.Exec(ctx, `INSERT INTO approval (org_id, kind, requester_user_id, status, expires_at, step, rule, rule_snapshot, step_deadline)
				VALUES ($1, 'access', $2, 'pending', now() + interval '1 hour', $3, NULLIF($4, ''), NULLIF($5, '')::jsonb, now())`,
				f.OrgID, f.MemberID, step, rule, snapshot)
			return err
		}
		require.NoError(t, approval(1, "chain", `{"steps":[]}`))
		violates(t, approval(0, "chain", ""), "23514", "approval_rule_snapshot_check")
		violates(t, approval(0, "", `{}`), "23514", "approval_rule_snapshot_check")
		violates(t, approval(0, "Chain!", `{}`), "23514", "approval_rule_check")
		violates(t, approval(-1, "", ""), "23514", "approval_step_check")
	})

	t.Run("votes and approvers", func(t *testing.T) {
		otherOrg := dbtest.Org(t, pool)
		outsider := dbtest.User(t, pool, otherOrg, principal.RoleMember)
		vote := func(org, user uuid.UUID, step int, decision, via string) error {
			_, err := pool.Exec(ctx, `INSERT INTO approval_vote (approval_id, org_id, step, user_id, decision, via)
				VALUES ($1, $2, $3, $4, $5, $6)`, old, org, step, user, decision, via)
			return err
		}
		require.NoError(t, vote(f.OrgID, f.OwnerID, 0, "approve", "ui"))
		require.NoError(t, vote(f.OrgID, uuid.New(), 1, "deny", "oncall"), "user_id has no FK")
		violates(t, vote(f.OrgID, f.AdminID, 0, "maybe", "ui"), "23514", "approval_vote_decision_check")
		violates(t, vote(f.OrgID, f.AdminID, 0, "approve", "Slack"), "23514", "approval_vote_via_check")
		violates(t, vote(f.OrgID, f.AdminID, -1, "approve", "ui"), "23514", "approval_vote_step_check")
		violates(t, vote(f.OrgID, f.OwnerID, 1, "deny", "ui"), "23505", "approval_vote_pkey")
		violates(t, vote(otherOrg, f.AdminID, 0, "approve", "ui"), "23503", "approval_vote_approval_id_org_id_fkey")
		assert.Equal(t, 1, count22(t, pool, `SELECT count(*) FROM approval_vote WHERE user_id = '`+f.OwnerID.String()+`'
			AND step = 0 AND decision = 'approve' AND comment = '' AND via = 'ui'`), "one vote per user, defaults")

		approver := func(org, user uuid.UUID, step int, source string) error {
			_, err := pool.Exec(ctx, `INSERT INTO approval_approver (approval_id, org_id, step, user_id, source)
				VALUES ($1, $2, $3, $4, $5)`, old, org, step, user, source)
			return err
		}
		require.NoError(t, approver(f.OrgID, f.AdminID, 0, "oncall"))
		require.NoError(t, approver(f.OrgID, f.AdminID, 1, "oncall"))
		violates(t, approver(f.OrgID, f.AdminID, 0, "oncall"), "23505", "approval_approver_pkey")
		violates(t, approver(f.OrgID, f.MemberID, 0, "On-Call"), "23514", "approval_approver_source_check")
		violates(t, approver(f.OrgID, f.MemberID, -1, "oncall"), "23514", "approval_approver_step_check")
		violates(t, approver(f.OrgID, outsider, 0, "oncall"), "23503", "approval_approver_org_id_user_id_fkey")
		violates(t, approver(otherOrg, outsider, 0, "oncall"), "23503", "approval_approver_approval_id_org_id_fkey")

		_, err := pool.Exec(ctx, "DELETE FROM membership WHERE org_id = $1 AND user_id = $2", f.OrgID, f.AdminID)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, "SELECT count(*) FROM approval_approver WHERE user_id = '"+f.AdminID.String()+"'"), "approver goes with membership")
		require.NoError(t, approver(f.OrgID, f.MemberID, 0, "chain"))
		_, err = pool.Exec(ctx, "DELETE FROM approval WHERE id = $1", old)
		require.NoError(t, err)
		assert.Zero(t, count22(t, pool, "SELECT count(*) FROM approval_vote")+count22(t, pool, "SELECT count(*) FROM approval_approver"),
			"votes and approvers go with their approval")
	})

	_, err = pr.DownTo(ctx, 500)
	require.NoError(t, err)
	assert.Equal(t, []int{0, 0, 0, 0}, schema())
	_, err = pr.Up(ctx)
	require.NoError(t, err)
	assert.Equal(t, []int{5, 2, 2, 2}, schema())
}
