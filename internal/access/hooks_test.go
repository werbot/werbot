package access_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/principal"
	"github.com/werbot/werbot/sdk"
)

// testHook records the approvals it is called with and then runs fn.
type testHook struct {
	mu    sync.Mutex
	calls []sdk.Approval
	fn    func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error
}

func (h *testHook) OnCreate(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
	h.mu.Lock()
	h.calls = append(h.calls, a)
	fn := h.fn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, tx, a)
	}
	return nil
}

// set changes fn under the lock.
func (h *testHook) set(fn func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fn = fn
}

// got returns the approvals the hook was called with and forgets them.
func (h *testHook) got() []sdk.Approval {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := h.calls
	h.calls = nil
	return out
}

// hookOn registers a new active hook with svc and returns it with its switch.
func hookOn(svc *access.Service) (*testHook, *atomic.Bool) {
	h, active := &testHook{}, &atomic.Bool{}
	active.Store(true)
	svc.AddHook(h, whenSet(active))
	return h, active
}

// TestHookOnCreate: an active hook runs in the creation tx of every kind; a
// pending approval is created and evaluated first, an auto or break-glass one
// approved. A hook error or panic rolls the creation back.
func TestHookOnCreate(t *testing.T) {
	svc, pool, f, _, _ := newTestService(t)
	pol := f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	h, active := hookOn(svc)

	a := pending(t, svc, f, f.MemberID)
	assert.Equal(t, []sdk.Approval{{ID: a.ID, OrgID: f.OrgID, RequesterUserID: f.MemberID, PolicyID: &pol, ResourceID: &f.ResourceID,
		Kind: "access", Status: sdk.ApprovalPending, Step: 0, CreatedAt: a.CreatedAt, ExpiresAt: a.ExpiresAt,
		Reason: "x", Title: loginOf(t, pool, f.MemberID) + " requests access to web", URL: "https://werbot.test/activity/requests?id=" + a.ID.String(),
		PolicyIDs: []uuid.UUID{pol}}}, h.got())

	before := approvals(t, pool)
	for name, fn := range map[string]func(context.Context, pgx.Tx, sdk.Approval) error{
		"error": func(context.Context, pgx.Tx, sdk.Approval) error { return errors.New("boom") },
		"panic": func(context.Context, pgx.Tx, sdk.Approval) error { panic("hook") },
	} {
		h.set(fn)
		_, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x"})
		require.ErrorIs(t, err, apperr.ErrFailedPrecondition, name)
		assert.ErrorContains(t, err, "approval hook failed", name)
		assert.Len(t, h.got(), 1, name)
		assert.Equal(t, before, approvals(t, pool), "%s: the creation is rolled back", name)
	}
	h.set(nil)

	active.Store(false)
	pending(t, svc, f, f.MemberID)
	assert.Empty(t, h.got(), "an inactive hook is not called")
	active.Store(true)

	cmd, err := svc.RequestCommandApproval(bg, commandInput(f))
	require.NoError(t, err)
	calls := h.got()
	require.Len(t, calls, 1)
	assert.Equal(t, cmd.ID, calls[0].ID)
	assert.Equal(t, "command", calls[0].Kind)

	setPolicy(t, pool, pol, "mode = 'auto'")
	auto, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x"})
	require.NoError(t, err)
	setPolicy(t, pool, pol, "mode = 'manual', break_glass = true")
	glass, err := svc.CreateRequest(bg, f.Principal(f.MemberID), access.CreateRequestInput{ResourceID: &f.ResourceID, Reason: "x", BreakGlass: true})
	require.NoError(t, err)
	calls = h.got()
	require.Len(t, calls, 2)
	for i, id := range []uuid.UUID{auto.ID, glass.ID} {
		assert.Equal(t, id, calls[i].ID)
		assert.Equal(t, sdk.ApprovalApproved, calls[i].Status, "auto and break-glass run the hooks once approved")
		assert.NotEmpty(t, grants(t, pool, id), "the grants exist when the hook runs")
	}
}

// TestHookOnCreatePlan: a proposed plan runs the hooks too.
func TestHookOnCreatePlan(t *testing.T) {
	e := newPlanEnv(t)
	h, _ := hookOn(e.svc)
	a := e.propose(t, 0, "web", "systemctl restart nginx")
	calls := h.got()
	require.Len(t, calls, 1)
	assert.Equal(t, a.ID, calls[0].ID)
	assert.Equal(t, "plan", calls[0].Kind)
}

// TestHookApproverCountsAsApprover: a request no one could approve by policy
// or by its rule is created when a hook adds an approver, who gets the mail.
func TestHookApproverCountsAsApprover(t *testing.T) {
	svc, pool, _, q, _ := newTestService(t)
	org := dbtest.Org(t, pool)
	owner := dbtest.User(t, pool, org, principal.RoleOwner)
	helper := dbtest.User(t, pool, org, principal.RoleMember)
	r := dbtest.Resource(t, pool, org, "db", nil)
	f := dbtest.Fixture{OrgID: org}
	f.ApprovalPolicy(t, pool, "all", access.ModeManual, onResource(r), allUsers, noOne)
	request := func() (access.Approval, error) {
		return svc.CreateRequest(bg, principal.Principal{UserID: owner, OrgID: org, Role: principal.RoleOwner},
			access.CreateRequestInput{ResourceID: &r, Reason: "x", Duration: time.Hour})
	}
	_, err := request()
	require.ErrorContains(t, err, "no one can approve this request", "control: the sole owner asks")

	h, _ := hookOn(svc)
	h.set(func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
		return svc.Approvals().AddApprovers(ctx, tx, a.ID, []uuid.UUID{helper}, "oncall")
	})
	q.Reset()
	a, err := request()
	require.NoError(t, err)
	assert.Equal(t, access.StatusPending, a.Status)
	assert.Equal(t, []string{emailOf(t, pool, helper)}, q.To("access_request"), "one mail, from AddApprovers")
	_, err = svc.Decide(bg, principal.Principal{UserID: helper, OrgID: org, Role: principal.RoleMember}, a.ID, true, "")
	require.NoError(t, err, "the added approver decides")
}

// TestHookApproverCountsUnderRule: a module rule that names no one but the
// requester still gets the request created when a hook adds an approver.
func TestHookApproverCountsUnderRule(t *testing.T) {
	e := newRuleEnv(t)
	e.rule.set(func(r *testRule) { r.notify = []uuid.UUID{e.f.MemberID} })
	_, err := e.request()
	require.ErrorContains(t, err, "no one can approve this request", "control: only the requester is named")
	h, _ := hookOn(e.svc)
	h.set(func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
		return e.svc.Approvals().AddApprovers(ctx, tx, a.ID, []uuid.UUID{e.f.AdminID}, "oncall")
	})
	a := e.pending(t)
	assert.Equal(t, []uuid.UUID{a.ID}, toApprove(t, e.svc, e.f, e.f.AdminID))
}

// TestHookApproverMailedOnce: an approver by policy whom a hook adds too
// gets one access_request mail.
func TestHookApproverMailedOnce(t *testing.T) {
	svc, pool, f, q, _ := newTestService(t)
	f.ApprovalPolicy(t, pool, "prod", access.ModeManual, onResource(f.ResourceID), allUsers, noOne)
	h, _ := hookOn(svc)
	h.set(func(ctx context.Context, tx pgx.Tx, a sdk.Approval) error {
		return svc.Approvals().AddApprovers(ctx, tx, a.ID, []uuid.UUID{f.AdminID}, "oncall")
	})
	pending(t, svc, f, f.MemberID)
	assert.ElementsMatch(t, []string{emailOf(t, pool, f.OwnerID), emailOf(t, pool, f.AdminID)}, q.To("access_request"))
}
