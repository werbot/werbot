package access_test

import (
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// TestSetPolicyRuleAutoCondition: a policy with an auto condition reads it
// back, never gets a module rule (the module's tx goes on after the
// refusal) and never becomes auto; a policy without one still does both.
func TestSetPolicyRuleAutoCondition(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	plain := f.ApprovalPolicy(t, pool, "plain", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	cond := f.ApprovalPolicy(t, pool, "cond", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	_, err := pool.Exec(bg, "UPDATE approval_policy SET auto_condition = 'context.risk < 30' WHERE id = $1", cond)
	require.NoError(t, err)
	p := f.Principal(f.OwnerID)
	policy := func(id uuid.UUID) access.ApprovalPolicy {
		list, err := svc.ListApprovalPolicies(bg, f.OrgID)
		require.NoError(t, err)
		i := slices.IndexFunc(list, func(x access.ApprovalPolicy) bool { return x.ID == id })
		require.GreaterOrEqual(t, i, 0)
		return list[i]
	}
	assert.Equal(t, "context.risk < 30", policy(cond).AutoCondition)
	assert.Empty(t, policy(plain).AutoCondition)

	t.Run("module rule", func(t *testing.T) {
		set := func(tx pgx.Tx, id uuid.UUID, rule string) error {
			return svc.Approvals().SetPolicyRule(bg, tx, f.OrgID, id, rule)
		}
		require.NoError(t, inOrg(pool, f.OrgID, func(tx pgx.Tx) error {
			require.NoError(t, set(tx, plain, "chain"), "control: a policy without a condition takes a rule")
			err := set(tx, cond, "chain")
			require.ErrorIs(t, err, sdk.ErrInvalidArgument)
			assert.ErrorContains(t, err, "approval rule and auto condition cannot be combined")
			return set(tx, plain, "")
		}), "the module's tx goes on after a refusal")
		assert.Empty(t, policy(cond).Rule)
		assert.Empty(t, policy(plain).Rule, "the tx committed")
	})

	t.Run("mode auto", func(t *testing.T) {
		in := policy(plain)
		in.Mode = access.ModeAuto
		_, err := svc.UpdateApprovalPolicy(bg, p, in)
		require.NoError(t, err, "control: a policy without a condition becomes auto")

		in = policy(cond)
		in.Name = "renamed"
		got, err := svc.UpdateApprovalPolicy(bg, p, in)
		require.NoError(t, err, "control: a manual update keeps the condition")
		assert.Equal(t, "context.risk < 30", got.AutoCondition)

		audits := func() (n int) {
			require.NoError(t, pool.QueryRow(bg, `SELECT count(*) FROM audit_event WHERE org_id = $1
				AND action = 'approval_policy.update' AND target_id = $2`, f.OrgID, cond.String()).Scan(&n))
			return n
		}
		before := audits()
		in.Mode = access.ModeAuto
		_, err = svc.UpdateApprovalPolicy(bg, p, in)
		require.ErrorIs(t, err, apperr.ErrInvalidArgument)
		assert.ErrorContains(t, err, "auto condition applies only to manual policies")
		assert.Equal(t, access.ModeManual, policy(cond).Mode)
		assert.Equal(t, before, audits(), "the refused update is rolled back with its audit")

		in.Mode, in.Name = access.ModeManual, "after"
		_, err = svc.UpdateApprovalPolicy(bg, p, in)
		require.NoError(t, err, "the policy takes updates after a refusal")
		assert.Equal(t, "after", policy(cond).Name)
		assert.Equal(t, before+1, audits())
	})
}

// TestApprovalRiskRead: the stored risk of an approval reads back; none is nil.
func TestApprovalRiskRead(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	insert := func(risk *int) uuid.UUID {
		var id uuid.UUID
		require.NoError(t, pool.QueryRow(bg, `INSERT INTO approval (org_id, kind, requester_user_id, resource_id, duration, status, expires_at, risk)
			VALUES ($1, 'access', $2, $3, interval '1 hour', 'pending', now() + interval '1 hour', $4) RETURNING id`,
			f.OrgID, f.MemberID, f.ResourceID, risk).Scan(&id))
		return id
	}
	scored, unscored := insert(new(42)), insert(nil)
	got, err := svc.GetRequest(bg, f.Principal(f.OwnerID), scored)
	require.NoError(t, err)
	assert.Equal(t, new(42), got.Risk)
	got, err = svc.GetRequest(bg, f.Principal(f.OwnerID), unscored)
	require.NoError(t, err)
	assert.Nil(t, got.Risk)
}
