package access_test

import (
	"context"
	"errors"
	"testing"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
)

// errFakeCondition is what the fake validator says of any condition but
// validCond; the core wires policy.ValidateApprovalCondition, tested in
// internal/policy.
var errFakeCondition = errors.New("invalid auto condition: unknown attribute")

const validCond = "context.risk < 30"

func fakeValidate(cond string) error {
	if cond == validCond {
		return nil
	}
	return errFakeCondition
}

// condSetup is setup with a condition validator.
func condSetup(t *testing.T) (env, *access.ApprovalPolicyHandler) {
	t.Helper()
	e := setup(t)
	e.svc = access.New(e.pool, nil, nil, access.Config{ValidateCondition: fakeValidate})
	return e, access.NewApprovalPolicyHandler(e.svc)
}

// conditionAudits returns data.auto_condition of the events of action, oldest first.
func conditionAudits(t *testing.T, e env, action string) []any {
	t.Helper()
	rows, err := e.pool.Query(bg, "SELECT data FROM audit_event WHERE org_id = $1 AND action = $2 ORDER BY created_at, id", e.org, action)
	require.NoError(t, err)
	defer rows.Close()
	var out []any
	for rows.Next() {
		var d map[string]any
		require.NoError(t, rows.Scan(&d))
		out = append(out, d["auto_condition"])
	}
	require.NoError(t, rows.Err())
	return out
}

func storedCondition(t *testing.T, e env, id string) *string {
	t.Helper()
	var c *string
	require.NoError(t, e.pool.QueryRow(bg, "SELECT auto_condition FROM approval_policy WHERE id = $1", id).Scan(&c))
	return c
}

// TestApprovalPolicyAutoConditionRPC: a manual policy takes, keeps and
// clears an auto condition, audited; an auto policy, a ruled policy and an
// invalid text are refused; only owner and admin reach it. Fresh MFA comes
// from the interceptor before the handler (internal/app freshMFAProcedures).
func TestApprovalPolicyAutoConditionRPC(t *testing.T) {
	e, h := condSetup(t)
	sel := &werbotv1.ResourceSelector{Labels: map[string]string{"env": "prod"}}
	all := &werbotv1.Subjects{AllUsers: true}
	cond := validCond
	create := func(name, mode, c string) (*werbotv1.ApprovalPolicy, error) {
		res, err := h.CreateApprovalPolicy(e.ctx, connect.NewRequest(&werbotv1.CreateApprovalPolicyRequest{Name: name, Mode: mode,
			ResourceSelector: sel, Requesters: all, AutoCondition: &c}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetApprovalPolicy(), nil
	}
	update := func(id string, c *string) (*werbotv1.ApprovalPolicy, error) {
		res, err := h.UpdateApprovalPolicy(e.ctx, connect.NewRequest(&werbotv1.UpdateApprovalPolicyRequest{Id: id, Name: "prod", Mode: "manual",
			ResourceSelector: sel, Requesters: all, AutoCondition: c}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetApprovalPolicy(), nil
	}

	got, err := create("prod", "manual", cond)
	require.NoError(t, err)
	assert.Equal(t, cond, got.GetAutoCondition())
	list, err := h.ListApprovalPolicies(e.ctx, connect.NewRequest(&werbotv1.ListApprovalPoliciesRequest{}))
	require.NoError(t, err)
	assert.Equal(t, cond, list.Msg.GetApprovalPolicies()[0].GetAutoCondition(), "listed")
	assert.Equal(t, []any{cond}, conditionAudits(t, e, "approval_policy.create"))

	for _, c := range []struct{ name, mode, cond, msg string }{
		{"auto", "auto", cond, "auto condition applies only to manual policies"},
		{"auto typo", "auto", "context.rsik < 30", "auto condition applies only to manual policies"},
		{"typo", "manual", "context.rsik < 30", errFakeCondition.Error()},
	} {
		_, err = create(c.name, c.mode, c.cond)
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err), c.name)
		assert.ErrorContains(t, err, c.msg, c.name)
	}
	_, err = create("plain", "manual", "")
	require.NoError(t, err, `"" creates a policy without a condition`)

	got, err = update(got.GetId(), nil)
	require.NoError(t, err)
	assert.Equal(t, cond, got.GetAutoCondition(), "unset keeps it")
	got, err = update(got.GetId(), ptr(""))
	require.NoError(t, err)
	assert.Nil(t, got.AutoCondition, `"" removes it`)
	assert.Nil(t, storedCondition(t, e, got.GetId()))
	assert.Equal(t, []any{cond, ""}, conditionAudits(t, e, "approval_policy.update"))

	setPolicy(t, e.pool, uuid.MustParse(got.GetId()), "rule = 'chain'")
	_, err = update(got.GetId(), &cond)
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.ErrorContains(t, err, "approval rule and auto condition cannot be combined")
	assert.Nil(t, storedCondition(t, e, got.GetId()), "a ruled policy keeps no condition")

	member := dbtest.User(t, e.pool, e.org, "member")
	ctx := principal.With(context.Background(), principal.Principal{UserID: member, OrgID: e.org, Role: "member"})
	_, err = h.UpdateApprovalPolicy(ctx, connect.NewRequest(&werbotv1.UpdateApprovalPolicyRequest{Id: got.GetId(), Name: "prod",
		Mode: "manual", ResourceSelector: sel, Requesters: all, AutoCondition: &cond}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
}

// TestApprovalPolicyAutoConditionNoValidator: without ValidateCondition a
// condition is refused on write (fail-closed); a policy without one is
// written.
func TestApprovalPolicyAutoConditionNoValidator(t *testing.T) {
	e := setup(t)
	h := access.NewApprovalPolicyHandler(e.svc)
	req := func(c string) *connect.Request[werbotv1.CreateApprovalPolicyRequest] {
		return connect.NewRequest(&werbotv1.CreateApprovalPolicyRequest{Name: "p" + c, Mode: "manual",
			ResourceSelector: &werbotv1.ResourceSelector{Labels: map[string]string{"env": "prod"}},
			Requesters:       &werbotv1.Subjects{AllUsers: true}, AutoCondition: &c})
	}
	_, err := h.CreateApprovalPolicy(e.ctx, req(""))
	require.NoError(t, err, "control: no condition")
	_, err = h.CreateApprovalPolicy(e.ctx, req(validCond))
	assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
	assert.Equal(t, []any{""}, conditionAudits(t, e, "approval_policy.create"), "the refusal wrote nothing")
}
