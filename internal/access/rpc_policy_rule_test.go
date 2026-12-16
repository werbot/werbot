package access_test

import (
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

// policyRow reads the mode and the rule of policy id.
func policyRow(t *testing.T, e env, id uuid.UUID) (mode string, rule *string) {
	t.Helper()
	require.NoError(t, e.pool.QueryRow(bg, "SELECT mode, rule FROM approval_policy WHERE id = $1", id).Scan(&mode, &rule))
	return mode, rule
}

// updateAudits returns the data of the approval_policy.update events, oldest first.
func updateAudits(t *testing.T, e env) []map[string]any {
	t.Helper()
	rows, err := e.pool.Query(bg, "SELECT data FROM audit_event WHERE action = 'approval_policy.update' ORDER BY created_at, id")
	require.NoError(t, err)
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var d map[string]any
		require.NoError(t, rows.Scan(&d))
		out = append(out, d)
	}
	require.NoError(t, rows.Err())
	return out
}

// TestApprovalPolicyRuleField: the API reads the module rule of a policy and
// may only keep or remove it: an unset rule keeps it, the current one keeps
// it, "" removes it (audited), any other value is refused; a ruled policy
// cannot be auto; only owner and admin reach it.
func TestApprovalPolicyRuleField(t *testing.T) {
	e := setup(t)
	h := access.NewApprovalPolicyHandler(e.svc)
	sel := &werbotv1.ResourceSelector{Labels: map[string]string{"env": "prod"}}
	all := &werbotv1.Subjects{AllUsers: true}
	created, err := h.CreateApprovalPolicy(e.ctx, connect.NewRequest(&werbotv1.CreateApprovalPolicyRequest{Name: "prod", Mode: "manual",
		ResourceSelector: sel, Requesters: all}))
	require.NoError(t, err)
	assert.Empty(t, created.Msg.GetApprovalPolicy().GetRule(), "a new policy has the core rule")
	id := uuid.MustParse(created.Msg.GetApprovalPolicy().GetId())
	setPolicy(t, e.pool, id, "rule = 'chain'")
	// another ruled policy listed before "prod": updates must act on their own policy only
	other, err := h.CreateApprovalPolicy(e.ctx, connect.NewRequest(&werbotv1.CreateApprovalPolicyRequest{Name: "beta", Mode: "manual",
		ResourceSelector: sel, Requesters: all}))
	require.NoError(t, err)
	otherID := uuid.MustParse(other.Msg.GetApprovalPolicy().GetId())
	setPolicy(t, e.pool, otherID, "rule = 'other'")
	update := func(mode string, rule *string) (*werbotv1.ApprovalPolicy, error) {
		res, err := h.UpdateApprovalPolicy(e.ctx, connect.NewRequest(&werbotv1.UpdateApprovalPolicyRequest{Id: id.String(), Name: "prod",
			Mode: mode, ResourceSelector: sel, Requesters: all, Rule: rule}))
		if err != nil {
			return nil, err
		}
		return res.Msg.GetApprovalPolicy(), nil
	}
	refused := func(err error, text string) {
		t.Helper()
		assert.Equal(t, connect.CodeInvalidArgument, connect.CodeOf(err))
		assert.ErrorContains(t, err, text)
		mode, rule := policyRow(t, e, id)
		assert.Equal(t, "manual", mode, "a refused update changes nothing")
		assert.Equal(t, ptr("chain"), rule, "a refused update changes nothing")
	}

	list, err := h.ListApprovalPolicies(e.ctx, connect.NewRequest(&werbotv1.ListApprovalPoliciesRequest{}))
	require.NoError(t, err)
	require.Len(t, list.Msg.GetApprovalPolicies(), 2)
	assert.Equal(t, []string{"other", "chain"}, []string{list.Msg.GetApprovalPolicies()[0].GetRule(), list.Msg.GetApprovalPolicies()[1].GetRule()})

	for _, rule := range []*string{nil, ptr("chain")} {
		got, err := update("manual", rule)
		require.NoError(t, err, "unset or the current rule keeps it")
		assert.Equal(t, "chain", got.GetRule())
	}
	_, err = update("manual", ptr("other"))
	refused(err, "approval rule is managed by its module")
	_, err = update("auto", nil)
	refused(err, "approval rules apply only to manual policies")

	member := dbtest.User(t, e.pool, e.org, principal.RoleMember)
	_, err = h.UpdateApprovalPolicy(principal.With(bg, principal.Principal{UserID: member, OrgID: e.org, Role: principal.RoleMember}),
		connect.NewRequest(&werbotv1.UpdateApprovalPolicyRequest{Id: id.String(), Name: "prod", Mode: "auto", ResourceSelector: sel,
			Requesters: all, Rule: ptr("")}))
	assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err))
	_, rule := policyRow(t, e, id)
	assert.Equal(t, ptr("chain"), rule, "a member resets nothing")
	audits := updateAudits(t, e)
	require.Len(t, audits, 2, "the two kept updates")
	for _, d := range audits {
		assert.NotContains(t, d, "rule", "an unchanged rule is not audited")
	}

	got, err := update("auto", ptr(""))
	require.NoError(t, err, "a reset and auto in one update")
	assert.Empty(t, got.GetRule())
	assert.Equal(t, "auto", got.GetMode())
	mode, rule := policyRow(t, e, id)
	assert.Equal(t, "auto", mode)
	assert.Nil(t, rule)
	audits = updateAudits(t, e)
	require.Len(t, audits, 3)
	assert.Equal(t, map[string]any{"name": "prod", "mode": "auto", "break_glass": false, "chat_approve": false, "rule": "", "auto_condition": ""}, audits[2])
	_, otherRule := policyRow(t, e, otherID)
	assert.Equal(t, ptr("other"), otherRule, "the reset leaves another policy's rule")

	_, err = update("auto", ptr(""))
	require.NoError(t, err, "resetting the core rule changes nothing")
	assert.NotContains(t, updateAudits(t, e)[3], "rule")
}
