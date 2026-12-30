package session_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// recPlans are the plans of a test: the days an organization keeps its
// recordings (0: no limit), or the error of its plan: when asked, in the
// transaction or before a deletion.
type recPlans struct {
	days              map[uuid.UUID]int
	errs, inTx, stale map[uuid.UUID]error
	asked             int
}

func newRecPlans() *recPlans {
	return &recPlans{days: map[uuid.UUID]int{}, errs: map[uuid.UUID]error{}, inTx: map[uuid.UUID]error{}, stale: map[uuid.UUID]error{}}
}

func (p *recPlans) keep(_ context.Context, org uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), func() error, error) {
	p.asked++
	if err := p.errs[org]; err != nil {
		return nil, nil, err
	}
	days := p.days[org]
	return func(_ context.Context, _ pgx.Tx, setting time.Duration) (time.Duration, error) {
		if d := time.Duration(days) * 24 * time.Hour; d != 0 && (setting == 0 || d < setting) {
			return d, p.inTx[org]
		}
		return setting, p.inTx[org]
	}, func() error { return p.stale[org] }, nil
}

func (e recEnv) planned(t *testing.T, plans *recPlans, locks *session.Locks) (int, error) {
	t.Helper()
	return session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(e.store, "fs"), e.keys, locks, plans.keep, time.Now(), nil)
}

// TestRecordingRetentionPerOrg: the shorter of the plan and the setting of the
// organization applies; B, whose plan sets none, keeps its recordings.
func TestRecordingRetentionPerOrg(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	b := dbtest.Seed(t, e.pool)
	old, mid, young := e.recorded(t, e.f, "8 days"), e.recorded(t, e.f, "6 days"), e.recorded(t, e.f, "2 days")
	inB := e.recorded(t, b, "8 days")
	plans.days[e.f.OrgID] = 7

	n, err := e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, e.kept(t, e.f.OrgID, old))
	assert.True(t, e.kept(t, e.f.OrgID, mid))
	ev := e.retentionEvents(t, e.f.OrgID)
	require.Len(t, ev, 1)
	before, err := time.Parse(time.RFC3339, ev[0]["before"].(string))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(-7*24*time.Hour), before, time.Minute, "the cutoff of the plan")

	e.exec(t, "UPDATE org_setting SET recording_retention = '30 days' WHERE org_id = $1", e.f.OrgID)
	n, err = e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Zero(t, n, "the plan is still the shorter one")
	again := e.recorded(t, e.f, "8 days")
	n, err = e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, e.kept(t, e.f.OrgID, again), "a longer setting does not lengthen the plan")

	e.exec(t, "UPDATE org_setting SET recording_retention = '3 days' WHERE org_id = $1", e.f.OrgID)
	n, err = e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, e.kept(t, e.f.OrgID, mid), "a shorter setting is stronger than the plan")
	assert.True(t, e.kept(t, e.f.OrgID, young))
	assert.True(t, e.kept(t, b.OrgID, inB), "B")
	assert.Empty(t, e.retentionEvents(t, b.OrgID))
}

// TestRecordingRetentionWithoutSetting: the plan applies to an organization
// without a row in org_setting.
func TestRecordingRetentionWithoutSetting(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	old, young := e.recorded(t, e.f, "8 days"), e.recorded(t, e.f, "6 days")
	e.exec(t, "DELETE FROM org_setting WHERE org_id = $1", e.f.OrgID)
	n, err := e.planned(t, plans, nil)
	require.NoError(t, err)
	require.Zero(t, n, "neither sets a retention")
	plans.days[e.f.OrgID] = 7
	n, err = e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, e.kept(t, e.f.OrgID, old))
	assert.True(t, e.kept(t, e.f.OrgID, young))
}

// TestRecordingRetentionPlanLocks: a rule that keeps a recording longer and a
// hold of a module without the grant are stronger than the plan.
func TestRecordingRetentionPlanLocks(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	ruled := e.recorded(t, e.f, "8 days")
	e.exec(t, "UPDATE recording SET retain_until = now() + interval '1 hour' WHERE session_id = $1", ruled)
	plans.days[e.f.OrgID] = 7
	n, err := e.planned(t, plans, nil)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.True(t, e.kept(t, e.f.OrgID, ruled), "retain_until")

	held := e.recorded(t, e.f, "8 days")
	hook, locks := &fakeHook{held: true}, session.NewLocks()
	locks.Add(hook, off)
	n, err = e.planned(t, plans, locks)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, 1, hook.helds)
	assert.True(t, e.kept(t, e.f.OrgID, held), "held")

	hook.held = false
	n, err = e.planned(t, plans, locks)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.False(t, e.kept(t, e.f.OrgID, held), "released")
	assert.True(t, e.kept(t, e.f.OrgID, ruled))
}

// TestRecordingRetentionPlanError (Ruling T9b-b): with a plan that is not
// known, or whose limit cannot be read, the setting of A and a rule that ran
// out still delete, what only the plan would delete stays, and so does what is
// held or kept by a rule. B goes on; the pass fails, so it is retried.
func TestRecordingRetentionPlanError(t *testing.T) {
	for name, errs := range map[string]func(*recPlans) map[uuid.UUID]error{
		"plan":  func(p *recPlans) map[uuid.UUID]error { return p.errs },
		"limit": func(p *recPlans) map[uuid.UUID]error { return p.inTx },
	} {
		t.Run(name, func(t *testing.T) {
			e, plans := newRecEnv(t), newRecPlans()
			b := dbtest.Seed(t, e.pool)
			bySetting, byRule, byPlan := e.recorded(t, e.f, "31 days"), e.recorded(t, e.f, "8 days"), e.recorded(t, e.f, "8 days")
			ruled, inB := e.recorded(t, e.f, "31 days"), e.recorded(t, b, "8 days")
			e.exec(t, "UPDATE org_setting SET recording_retention = '30 days' WHERE org_id = $1", e.f.OrgID)
			e.exec(t, "UPDATE recording SET retain_until = now() - interval '1 hour' WHERE session_id = $1", byRule)
			e.exec(t, "UPDATE recording SET retain_until = now() + interval '1 hour' WHERE session_id = $1", ruled)
			plans.days[e.f.OrgID], plans.days[b.OrgID] = 7, 7
			errs(plans)[e.f.OrgID] = errors.New("source down")

			hook, locks := &fakeHook{held: true}, session.NewLocks()
			locks.Add(hook, off)
			n, err := e.planned(t, plans, locks)
			require.ErrorContains(t, err, "source down")
			require.Zero(t, n, "held")
			assert.Equal(t, 3, hook.helds, "asked for bySetting, byRule and inB")

			hook.held = false
			n, err = e.planned(t, plans, locks)
			require.ErrorContains(t, err, "source down")
			assert.Equal(t, 3, n)
			assert.False(t, e.kept(t, e.f.OrgID, bySetting), "the setting")
			assert.False(t, e.kept(t, e.f.OrgID, byRule), "the rule")
			assert.True(t, e.kept(t, e.f.OrgID, byPlan), "only the plan")
			assert.True(t, e.kept(t, e.f.OrgID, ruled), "retain_until")
			assert.False(t, e.kept(t, b.OrgID, inB))

			clear(errs(plans))
			n, err = e.planned(t, plans, locks)
			require.NoError(t, err)
			assert.Equal(t, 1, n)
			assert.False(t, e.kept(t, e.f.OrgID, byPlan))
		})
	}
}

// TestRecordingRetentionPlanErrorPages: with a plan that is not known the walk
// goes through every page and asks for the plan once.
func TestRecordingRetentionPlanErrorPages(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	e.expiredMany(t)
	plans.errs[e.f.OrgID] = errors.New("source down")
	n, err := e.planned(t, plans, nil)
	require.ErrorContains(t, err, "source down")
	assert.Equal(t, 250, n)
	assert.Equal(t, 1, plans.asked)
}

// onDelete calls fn before the nth Delete, the first being 1.
type onDelete struct {
	session.RecordingStore
	fn func(n int)
	n  int
}

func (s *onDelete) Delete(ctx context.Context, org, sess uuid.UUID, objects []recordings.Object) error {
	s.n++
	s.fn(s.n)
	return s.RecordingStore.Delete(ctx, org, sess, objects)
}

// TestRecordingRetentionPlanRaised: a plan raised in the middle of a page
// deletes no other recording; the new plan and the setting apply to the rest.
func TestRecordingRetentionPlanRaised(t *testing.T) {
	for name, raised := range map[string]bool{"control": false, "raised": true} {
		t.Run(name, func(t *testing.T) {
			e, plans := newRecEnv(t), newRecPlans()
			for _, ago := range []string{"40 days", "31 days", "20 days", "10 days"} {
				e.recorded(t, e.f, ago)
			}
			e.exec(t, "UPDATE org_setting SET recording_retention = '30 days' WHERE org_id = $1", e.f.OrgID)
			plans.days[e.f.OrgID] = 7
			store := &onDelete{RecordingStore: e.store}
			keep := func(ctx context.Context, org uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), func() error, error) {
				clear(plans.stale) // the plan of now
				return plans.keep(ctx, org)
			}
			store.fn = func(n int) {
				if raised && n == 1 {
					plans.days[e.f.OrgID], plans.stale[e.f.OrgID] = 365, errors.New("invalidated")
				}
			}
			n, err := session.ApplyRecordingRetention(t.Context(), e.pool, session.StaticStores(store, "fs"), e.keys, nil, keep, time.Now(), nil)
			require.NoError(t, err)
			_, rows := e.retentionCounts(t)
			if !raised {
				assert.Equal(t, 4, n)
				assert.Zero(t, rows)
				return
			}
			assert.Equal(t, 2, n, "the one of the old plan and the one of the setting")
			assert.Equal(t, 2, rows)
		})
	}
}

// TestRecordingRetentionPlanNeverHolds: a plan that is out of date before the
// first recording, again and again, ends in a pass without it.
func TestRecordingRetentionPlanNeverHolds(t *testing.T) {
	e, plans := newRecEnv(t), newRecPlans()
	bySetting, byPlan := e.recorded(t, e.f, "31 days"), e.recorded(t, e.f, "8 days")
	e.exec(t, "UPDATE org_setting SET recording_retention = '30 days' WHERE org_id = $1", e.f.OrgID)
	plans.days[e.f.OrgID], plans.stale[e.f.OrgID] = 7, errors.New("invalidated")
	n, err := e.planned(t, plans, nil)
	require.ErrorContains(t, err, "invalidated")
	assert.Equal(t, 1, n)
	assert.Equal(t, 1, plans.asked)
	assert.False(t, e.kept(t, e.f.OrgID, bySetting))
	assert.True(t, e.kept(t, e.f.OrgID, byPlan))
}
