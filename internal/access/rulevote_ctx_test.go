package access_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/access"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/sdk"
)

// TestRuleCanceledContext: a request context that ends while a rule runs
// is returned as it is, never as a failed rule, and changes nothing.
func TestRuleCanceledContext(t *testing.T) {
	e := newRuleEnv(t)
	canceled := func(t *testing.T, call func(ctx context.Context, cancel func()) error) {
		t.Helper()
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		err := call(ctx, cancel)
		require.ErrorIs(t, err, context.Canceled)
		assert.NotErrorIs(t, err, apperr.ErrFailedPrecondition)
	}

	before := approvals(t, e.pool)
	canceled(t, func(ctx context.Context, cancel func()) error {
		e.rule.set(func(r *testRule) {
			r.snapshot = func(uuid.UUID, uuid.UUID) (json.RawMessage, error) { cancel(); return nil, ctx.Err() }
		})
		_, err := e.svc.CreateRequest(ctx, e.f.Principal(e.f.MemberID),
			access.CreateRequestInput{ResourceID: &e.f.ResourceID, Reason: "x"})
		return err
	})
	assert.Equal(t, before, approvals(t, e.pool), "Snapshot")
	e.rule.set(func(r *testRule) { r.snapshot = nil })

	a := e.pending(t)
	canceled(t, func(ctx context.Context, cancel func()) error {
		e.rule.set(func(r *testRule) {
			r.eligible = func(sdk.Approval, uuid.UUID) (bool, error) { cancel(); return false, ctx.Err() }
		})
		_, err := e.svc.Decide(ctx, e.f.Principal(e.f.AdminID), a.ID, true, "")
		return err
	})
	e.rule.set(func(r *testRule) { r.eligible = nil })
	canceled(t, func(ctx context.Context, cancel func()) error {
		e.rule.set(func(r *testRule) {
			r.evaluate = func(sdk.Approval, json.RawMessage, []sdk.Vote) (sdk.Evaluation, error) {
				cancel()
				return sdk.Evaluation{}, ctx.Err()
			}
		})
		_, err := e.svc.Decide(ctx, e.f.Principal(e.f.AdminID), a.ID, true, "")
		return err
	})
	assert.Empty(t, votes(t, e.pool, a.ID), "Eligible, Evaluate")
	assert.Equal(t, access.StatusPending, status(t, e.pool, a.ID))
	assert.Empty(t, eventData(t, e.pool, "access.request.approve", a.ID))
}
