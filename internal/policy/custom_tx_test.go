package policy

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

func TestCreateCustomTx(t *testing.T) {
	e := setup(t)
	p, _ := principal.From(e.ctx)
	in := sdk.CustomPolicyInput{Name: "from draft", Cedar: approvalCedar, Enabled: true,
		AuditData: map[string]any{"draft_id": "d1", "name": "other", "enabled": false, "support_request_id": "r"}}

	var id uuid.UUID
	require.NoError(t, dbx.InOrg(e.ctx, e.pool, e.org, e.owner, func(tx pgx.Tx) (err error) {
		id, err = e.svc.CreateCustomTx(e.ctx, tx, p, in)
		if err != nil {
			return err
		}
		_, err = e.svc.CreateCustomTx(e.ctx, tx, p, in)
		require.ErrorIs(t, err, apperr.ErrAlreadyExists, "a taken name")
		_, err = e.svc.CreateCustomTx(e.ctx, tx, p, sdk.CustomPolicyInput{Name: "broken", Cedar: "permit ("})
		require.ErrorIs(t, err, apperr.ErrInvalidArgument, "invalid Cedar")
		return nil // the refusals left tx usable: it commits
	}))

	list, err := e.svc.ListCustomPolicies(e.ctx, e.org)
	require.NoError(t, err)
	require.Len(t, list, 1)
	assert.Equal(t, id, list[0].ID)
	assert.Equal(t, CustomPolicyInput{Name: in.Name, Cedar: in.Cedar, Enabled: true}, list[0].CustomPolicyInput)
	assert.Equal(t, &e.owner, list[0].CreatedBy)
	assert.Equal(t, []string{`{"name": "from draft", "enabled": true, "draft_id": "d1"}`}, auditData(t, e, "custom_policy.create"),
		"AuditData joins the event without the mark of support access; the core keys win")
	var target string
	require.NoError(t, e.sys.QueryRow(e.ctx, "SELECT target_id FROM audit_event WHERE org_id = $1 AND action = 'custom_policy.create'",
		e.org).Scan(&target))
	assert.Equal(t, id.String(), target)
}

func TestCreateCustomTxRollback(t *testing.T) {
	e := setup(t)
	p, _ := principal.From(e.ctx)
	errAbort := errors.New("module failed")
	err := dbx.InOrg(e.ctx, e.pool, e.org, e.owner, func(tx pgx.Tx) error {
		_, err := e.svc.CreateCustomTx(e.ctx, tx, p, sdk.CustomPolicyInput{Name: "x", Cedar: approvalCedar, Enabled: true})
		require.NoError(t, err)
		return errAbort
	})
	require.ErrorIs(t, err, errAbort)

	list, err := e.svc.ListCustomPolicies(e.ctx, e.org)
	require.NoError(t, err)
	assert.Empty(t, list, "the caller's rollback removes the policy")
	assert.Empty(t, auditData(t, e, "custom_policy.create"), "and its audit event")
}
