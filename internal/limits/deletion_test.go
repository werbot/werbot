package limits

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

// forDeletion is the plan limit of recordings ForDeletion finds for orgID, 0
// for none.
func forDeletion(ctx context.Context, p *Plans, orgID uuid.UUID) (int64, error) {
	org, err := New(p).ForDeletion(ctx, orgID)
	return org.limits[sdk.LimitRecordingRetentionDays], err
}

func keepDays(n int64) sdk.Plan {
	return sdk.Plan{Name: "p", Limits: map[sdk.Limit]int64{sdk.LimitRecordingRetentionDays: n}}
}

// TestForDeletionWithoutSource: no plans, no limits and no error.
func TestForDeletionWithoutSource(t *testing.T) {
	p, _ := newPlans(t, nil)
	days, err := forDeletion(t.Context(), p, uuid.New())
	require.NoError(t, err)
	assert.Zero(t, days)
	org, err := (*Service)(nil).ForDeletion(t.Context(), uuid.New())
	require.NoError(t, err)
	assert.Equal(t, Org{}, org)
}

// TestForDeletionAsksAgain: the plan comes from the source, also when the
// cached one was never invalidated, and each organization has its own.
func TestForDeletionAsksAgain(t *testing.T) {
	a, b, src := uuid.New(), uuid.New(), newSource()
	src.set(a, keepDays(30))
	src.set(b, keepDays(7))
	p, _ := newPlans(t, src)
	require.Equal(t, "p", name(t, p, a))
	src.set(a, keepDays(365)) // nobody told this server
	for org, want := range map[uuid.UUID]int64{a: 365, b: 7} {
		days, err := forDeletion(t.Context(), p, org)
		require.NoError(t, err)
		assert.Equal(t, want, days)
	}
	plan, known := p.Get(t.Context(), a)
	assert.True(t, known)
	assert.Equal(t, keepDays(30).Limits, plan.Limits, "the cache stays as it is")
}

// TestForDeletionUnconfirmed: a last known plan, fresh or stale, and an
// unknown one are not confirmed while the source fails; its text is not told.
func TestForDeletionUnconfirmed(t *testing.T) {
	a, unknown, src := uuid.New(), uuid.New(), newSource()
	src.set(a, keepDays(30))
	p, _ := newPlans(t, src)
	days, err := forDeletion(t.Context(), p, a)
	require.NoError(t, err, "positive control")
	require.EqualValues(t, 30, days)
	require.Equal(t, "p", name(t, p, a))

	src.fail(errSource)
	refused := func(org uuid.UUID, desc string) {
		days, err := forDeletion(t.Context(), p, org)
		require.ErrorIs(t, err, ErrPlanUnconfirmed, desc)
		assert.NotContains(t, err.Error(), errSource.Error(), desc)
		assert.Zero(t, days, desc)
	}
	refused(a, "cached")
	p.Invalidate(a)
	require.Equal(t, "p", name(t, p, a), "control: For still uses the last known plan")
	refused(a, "stale")
	refused(unknown, "unknown")

	src.fail(nil)
	days, err = forDeletion(t.Context(), p, a)
	require.NoError(t, err, "the source answers again")
	assert.EqualValues(t, 30, days)
}

// TestForDeletionInvalidatedMeanwhile: an answer that an invalidation of the
// organization overtakes is not confirmed; one of another organization
// changes nothing.
func TestForDeletionInvalidatedMeanwhile(t *testing.T) {
	a := uuid.New()
	for desc, tc := range map[string]struct {
		invalidate func(*Plans)
		confirmed  bool
	}{
		"one":     {func(p *Plans) { p.Invalidate(a) }, false},
		"all":     {func(p *Plans) { p.InvalidateAll() }, false},
		"another": {func(p *Plans) { p.Invalidate(uuid.New()) }, true},
	} {
		t.Run(desc, func(t *testing.T) {
			var p *Plans
			p, _ = newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) {
				tc.invalidate(p)
				return keepDays(30), nil
			}))
			days, err := forDeletion(t.Context(), p, a)
			if tc.confirmed {
				require.NoError(t, err)
				assert.EqualValues(t, 30, days)
				return
			}
			require.ErrorIs(t, err, ErrPlanUnconfirmed)
			assert.Zero(t, days)
		})
	}
}

// TestForDeletionTimeout: a source that hangs holds the caller up for 2 s at
// most, heeding its context or not, and confirms nothing; a caller that ends
// waits no longer.
func TestForDeletionTimeout(t *testing.T) {
	for desc, heeds := range map[string]bool{"source heeds the context": true, "source ignores the context": false} {
		t.Run(desc, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				p, _ := newPlans(t, sourceFunc(func(ctx context.Context, _ uuid.UUID) (sdk.Plan, error) {
					if heeds {
						<-ctx.Done()
						return keepDays(1), ctx.Err()
					}
					<-release
					return keepDays(1), nil
				}))
				start := time.Now()
				days, err := forDeletion(t.Context(), p, uuid.New())
				require.ErrorIs(t, err, ErrPlanUnconfirmed)
				assert.Zero(t, days)
				assert.Equal(t, 2*time.Second, time.Since(start))

				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				defer cancel()
				start = time.Now()
				_, err = forDeletion(ctx, p, uuid.New())
				require.ErrorIs(t, err, ErrPlanUnconfirmed)
				assert.Equal(t, time.Second, time.Since(start))
				close(release)
			})
		})
	}
}

// TestForDeletionPanic: a source that panics confirms nothing.
func TestForDeletionPanic(t *testing.T) {
	p, _ := newPlans(t, sourceFunc(func(context.Context, uuid.UUID) (sdk.Plan, error) { panic("source") }))
	_, err := forDeletion(t.Context(), p, uuid.New())
	require.ErrorIs(t, err, ErrPlanUnconfirmed)
}

// TestForDeletionRetention: the Org gives the shorter of setting, plan and
// org_limit, as the one of For does.
func TestForDeletionRetention(t *testing.T) {
	e := newEnv(t)
	const l = sdk.LimitRecordingRetentionDays
	keep := func(orgID uuid.UUID) (keep time.Duration) {
		org, err := e.svc.ForDeletion(t.Context(), orgID)
		require.NoError(t, err)
		require.NoError(t, e.inOrg(t, orgID, func(tx pgx.Tx) (err error) {
			keep, err = org.Retention(t.Context(), tx, l, 0)
			return err
		}))
		return keep
	}
	e.limit(e.a.ID, l, 30)
	assert.Equal(t, 30*day, keep(e.a.ID))
	e.own(t, e.a.ID, l, new(int64(7)))
	assert.Equal(t, 7*day, keep(e.a.ID))
	assert.Zero(t, keep(e.b.ID), "B keeps for ever")
}

// TestForDeletionInvalidatedLater: an Org stops to be confirmed when the plan
// of its organization is invalidated; one of For and one without a source go on.
func TestForDeletionInvalidatedLater(t *testing.T) {
	const l = sdk.LimitAuditRetentionDays
	for desc, invalidate := range map[string]func(p *Plans, orgID uuid.UUID){
		"one": func(p *Plans, orgID uuid.UUID) { p.Invalidate(orgID) },
		"all": func(p *Plans, _ uuid.UUID) { p.InvalidateAll() },
	} {
		t.Run(desc, func(t *testing.T) {
			e := newEnv(t)
			e.limit(e.a.ID, l, 30)
			keep := func(org Org) (keep time.Duration, err error) {
				err = e.inOrg(t, e.a.ID, func(tx pgx.Tx) (err error) {
					keep, err = org.Retention(t.Context(), tx, l, 90*day)
					return err
				})
				return keep, err
			}
			org, err := e.svc.ForDeletion(t.Context(), e.a.ID)
			require.NoError(t, err)
			cached := e.svc.For(t.Context(), e.a.ID)
			e.svc.plans.Invalidate(e.b.ID)
			d, err := keep(org)
			require.NoError(t, err, "the plan of B")
			require.Equal(t, 30*day, d)
			require.NoError(t, org.Confirmed())

			invalidate(e.svc.plans, e.a.ID)
			d, err = keep(org)
			require.ErrorIs(t, err, ErrPlanUnconfirmed)
			assert.Equal(t, 90*day, d, "never the shorter one")
			require.ErrorIs(t, org.Confirmed(), ErrPlanUnconfirmed)
			_, err = keep(cached)
			require.NoError(t, err, "For")
			require.NoError(t, cached.Confirmed())

			org, err = e.svc.ForDeletion(t.Context(), e.a.ID)
			require.NoError(t, err, "asked again")
			require.NoError(t, org.Confirmed())
		})
	}
	open, _ := newPlans(t, nil)
	org, err := New(open).ForDeletion(t.Context(), uuid.New())
	require.NoError(t, err)
	open.InvalidateAll()
	require.NoError(t, org.Confirmed(), "without a source")
}

// TestForDeletionFree: only a confirmed plan with the state free is Free, in the answer of
// now, not of the cache; without an answer and without a source nothing is.
func TestForDeletionFree(t *testing.T) {
	a, src := uuid.New(), newSource()
	p, _ := newPlans(t, src)
	svc := New(p)
	for _, state := range []sdk.PlanState{sdk.PlanFree, sdk.PlanActive, sdk.PlanFrozen, sdk.PlanFree, ""} {
		src.set(a, sdk.Plan{State: state})
		org, err := svc.ForDeletion(t.Context(), a)
		require.NoError(t, err)
		assert.Equal(t, state == sdk.PlanFree, org.Free(), state)
	}
	open, _ := newPlans(t, nil)
	org, err := New(open).ForDeletion(t.Context(), a)
	require.NoError(t, err)
	assert.False(t, org.Free(), "no source")
}
