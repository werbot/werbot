package access_test

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// TestApprovalsView: the requester, an approver and an owner see the
// approval with its risk and facts, only the approver may decide it;
// anyone else, another organization and a context without a principal get
// sdk.ErrNotFound.
func TestApprovalsView(t *testing.T) {
	e := newCtxEnv(t, &testContext{name: "risk", attrs: map[string]any{"risk": 42}})
	prod := dbtest.Resource(t, e.pool, e.f.OrgID, "prod", map[string]string{"env": "prod"})
	e.f.ApprovalPolicy(t, e.pool, "prod", access.ModeManual, onResource(prod), allUsers, `{"users": ["`+e.f.OtherMemberID.String()+`"]}`)
	req := e.request(t, prod)
	view := func(p principal.Principal) (sdk.Approval, bool, error) {
		return e.svc.Approvals().View(principal.With(bg, p), req.ID)
	}

	for _, c := range []struct {
		name      string
		user      uuid.UUID
		canDecide bool
	}{
		{"requester", e.f.MemberID, false},
		{"approver", e.f.OtherMemberID, true},
		{"owner", e.f.OwnerID, false},
	} {
		a, canDecide, err := view(e.f.Principal(c.user))
		require.NoError(t, err, c.name)
		assert.Equal(t, req.ID, a.ID, c.name)
		assert.Equal(t, c.canDecide, canDecide, c.name)
		assert.Equal(t, new(42), a.Risk, c.name)
		assert.Equal(t, []map[string]string{{"env": "prod"}}, a.ResourceLabels, c.name)
	}

	outsider := dbtest.User(t, e.pool, e.f.OrgID, principal.RoleMember)
	_, _, err := view(e.f.Principal(outsider))
	assert.ErrorIs(t, err, sdk.ErrNotFound, "a member who neither asked nor approves")
	other := dbtest.Org(t, e.pool)
	_, _, err = view(principal.Principal{UserID: dbtest.User(t, e.pool, other, principal.RoleOwner), OrgID: other, Role: principal.RoleOwner})
	assert.ErrorIs(t, err, sdk.ErrNotFound, "an owner of another organization")
	_, _, err = e.svc.Approvals().View(bg, req.ID)
	assert.ErrorIs(t, err, sdk.ErrNotFound, "no principal")

	got, err := e.svc.Approvals().Get(orgOf(e.f), req.ID)
	require.NoError(t, err)
	assert.Equal(t, new(42), got.Risk)
	assert.Equal(t, []map[string]string{{"env": "prod"}}, got.ResourceLabels)
	assert.Nil(t, got.Classes)
}
