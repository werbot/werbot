package audit_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/sdk/recordings"
)

// asks records the order in which the organizations are asked for.
func (e *orgEnv) asks(order *[]uuid.UUID, before func(ctx context.Context, org uuid.UUID)) audit.PlanKeep {
	return func(ctx context.Context, org uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), error) {
		*order = append(*order, org)
		if before != nil {
			before(ctx, org)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return e.plans.keep(ctx, org)
	}
}

// blockedFirst runs the retention until the blocked organization A had the
// first turn, and asserts that B lost its old events in every run.
func (e *orgEnv) blockedFirst(t *testing.T, limit time.Duration, block func(ctx context.Context, org uuid.UUID)) {
	t.Helper()
	for range 30 {
		e.events(t, e.b, 60)
		var order []uuid.UUID
		r := audit.NewOrgRetention(e.pool, 0, e.asks(&order, block), nil, slog.New(slog.DiscardHandler))
		r.SetTurns(time.Second, limit)
		require.NoError(t, r.Run(t.Context(), e.now))
		e.left(t, e.a, 60, 5)
		e.left(t, e.b, 5)
		if order[0] == e.a {
			return
		}
	}
	t.Fatal("A never came first")
}

// TestOrgRetentionBlockedOrg: an organization whose plan is slow or whose
// rows are locked does not keep the other from its turn, also when it comes
// first; nothing of it is deleted until it is free.
func TestOrgRetentionBlockedOrg(t *testing.T) {
	setup := func(t *testing.T) *orgEnv {
		e := newOrgEnv(t)
		e.events(t, e.a, 60, 5)
		e.events(t, e.b, 5)
		e.plans.days[e.a], e.plans.days[e.b] = 30, 30
		return e
	}
	t.Run("slow plan", func(t *testing.T) {
		e := setup(t)
		e.blockedFirst(t, time.Second, func(ctx context.Context, org uuid.UUID) {
			if org == e.a {
				<-ctx.Done()
			}
		})
		e.runOrgs(t, 0)
		e.left(t, e.a, 5)
	})
	t.Run("locked rows", func(t *testing.T) {
		e := setup(t)
		tx := e.hold(t, "SELECT 1 FROM audit_event WHERE org_id = $1 FOR UPDATE", e.a)
		e.blockedFirst(t, time.Second, nil)
		require.NoError(t, tx.Rollback(t.Context()))
		e.runOrgs(t, 0)
		e.left(t, e.a, 5)
	})
}

// TestOrgRetentionLockTimeout: a wait for a locked row ends after 5 s, long
// before the turn does.
func TestOrgRetentionLockTimeout(t *testing.T) {
	e := newOrgEnv(t)
	e.events(t, e.a, 60)
	e.plans.days[e.a] = 30
	tx := e.hold(t, "SELECT 1 FROM audit_event WHERE org_id = $1 FOR UPDATE", e.a)
	start := time.Now()
	e.runOrgs(t, 0)
	assert.Less(t, time.Since(start), 25*time.Second, "neither the statement timeout of 30 s nor the turn")
	e.left(t, e.a, 60)
	require.NoError(t, tx.Rollback(t.Context()))
}

// TestOrgRetentionTurns: organizations with many days take turns, and
// neither is always the first.
func TestOrgRetentionTurns(t *testing.T) {
	e := newOrgEnv(t)
	first := map[uuid.UUID]bool{}
	e.plans.days[e.a], e.plans.days[e.b] = 30, 30
	for range 30 {
		e.events(t, e.a, 90, 80, 70)
		e.events(t, e.b, 90, 80, 70)
		var order []uuid.UUID
		r := audit.NewOrgRetention(e.pool, 0, e.asks(&order, nil), nil, slog.New(slog.DiscardHandler))
		r.SetTurns(time.Nanosecond, time.Minute)
		require.NoError(t, r.Run(t.Context(), e.now))
		e.left(t, e.a)
		e.left(t, e.b)
		require.Len(t, order, 8, "a turn for each day and one that finds nothing")
		assert.Len(t, slices.Compact(order), 8, "by turns")
		if first[order[0]] = true; len(first) == 2 {
			return
		}
	}
	t.Fatal("always the same organization first")
}

// TestOrgRetentionResumes: a run that ends early keeps the days it finished,
// the next one goes on.
func TestOrgRetentionResumes(t *testing.T) {
	e := newOrgEnv(t)
	e.events(t, e.a, 100, 80, 60, 5)
	e.plans.days[e.a] = 30
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	reads := 0
	holds := func(ctx context.Context) ([]recordings.Window, error) {
		if reads++; reads == 9 { // both tables of two days are done, two reads each
			cancel()
		}
		return nil, ctx.Err()
	}
	require.NoError(t, audit.NewOrgRetention(e.pool, 0, e.plans.keep, asHolds(holds), slog.New(slog.DiscardHandler)).Run(ctx, e.now))
	e.left(t, e.a, 60, 5)
	e.runOrgs(t, 0)
	e.left(t, e.a, 5)
}

// gapCount is the number of export.gap events of org.
func (e *orgEnv) gapCount(t *testing.T, org uuid.UUID) (n int) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'export.gap'", org).Scan(&n))
	return n
}

// TestOrgRetentionGap: a run over several days tells each sink of A once per
// stream what it had not delivered of the events that go, and no sink of B.
func TestOrgRetentionGap(t *testing.T) {
	e := newOrgEnv(t)
	all := e.sink(t, e.a, "all", true, "audit", "queries")
	queries := e.sink(t, e.a, "queries", false, "queries")
	done := e.sink(t, e.a, "done", true, "audit", "queries")
	e.sink(t, e.b, "other", true, "audit", "queries")
	for _, org := range []uuid.UUID{e.a, e.b} {
		e.events(t, org, 100, 80, 60, 40, 5)
	}
	e.deliverAll(t, done)
	e.plans.days[e.a] = 30
	e.holds = []recordings.Window{{OrgID: e.a, From: e.ago(50), To: e.ago(35)}}

	r := e.retention(0)
	r.SetTurns(time.Nanosecond, time.Minute) // the gap is told once, however many turns
	require.NoError(t, r.Run(t.Context(), e.now))
	e.left(t, e.a, 40, 5)
	got := e.gaps(t, e.a)
	require.Len(t, got, 3)
	for k, stream := range map[string]string{key(all, "audit"): "audit", key(all, "queries"): "queries", key(queries, "queries"): "queries"} {
		assert.EqualValues(t, 3, got[k].Count, "%s: not the held and the young ones", k)
		assert.Equal(t, stream, got[k].Stream)
		assert.WithinDuration(t, e.ago(100), got[k].From, time.Second)
		assert.WithinDuration(t, e.ago(60), got[k].To, time.Second)
	}
	assert.Equal(t, 3, e.gapCount(t, e.a), "once per sink and stream")
	assert.Zero(t, e.gapCount(t, e.b))

	e.runOrgs(t, 0)
	assert.Equal(t, 3, e.gapCount(t, e.a), "nothing deleted, nothing told")
}

// TestOrgRetentionGapBound: a hold released during the run deletes no event
// the sinks were not told of.
func TestOrgRetentionGapBound(t *testing.T) {
	e := newOrgEnv(t)
	sink := e.sink(t, e.a, "s", true, "audit", "queries")
	e.events(t, e.a, 100, 80, 60, 5)
	e.plans.days[e.a] = 30
	reads := 0
	holds := func(context.Context) ([]recordings.Window, error) {
		if reads++; reads <= 4 { // the first day of both tables, before and after its DELETE
			return []recordings.Window{{OrgID: e.a, From: e.ago(70)}}, nil
		}
		return nil, nil
	}
	require.NoError(t, audit.NewOrgRetention(e.pool, 0, e.plans.keep, asHolds(holds), slog.New(slog.DiscardHandler)).Run(t.Context(), e.now))
	e.left(t, e.a, 60, 5)
	assert.EqualValues(t, 2, e.gaps(t, e.a)[key(sink, "audit")].Count)
}

// TestOrgRetentionPlanChangedDuringDelete: a plan that is invalidated or keeps
// longer once the rows of a day are deleted, before the commit, brings them
// back, and export.gap is not told. The next run deletes and tells them.
func TestOrgRetentionPlanChangedDuringDelete(t *testing.T) {
	for name, tc := range map[string]struct {
		keep time.Duration
		err  error
		left []int
	}{
		"control":     {30 * day, nil, []int{5}},
		"invalidated": {30 * day, errors.New("plan changed"), []int{60, 5}},
		"longer":      {90 * day, nil, []int{60, 5}},
		"for ever":    {0, nil, []int{60, 5}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newOrgEnv(t)
			sink := e.sink(t, e.a, "s", true, "audit")
			e.events(t, e.a, 60, 5)
			e.plans.days[e.a] = 30
			keep := func(context.Context, uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), error) {
				return func(ctx context.Context, tx pgx.Tx, _ time.Duration) (time.Duration, error) {
					var old int
					err := tx.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE org_id = $1 AND created_at < $2", e.a, e.ago(30)).Scan(&old)
					if err != nil || old > 0 {
						return 30 * day, err
					}
					return tc.keep, tc.err // the DELETE is done
				}, nil
			}
			require.NoError(t, audit.NewOrgRetention(e.pool, 0, keep, nil, slog.New(slog.DiscardHandler)).Run(t.Context(), e.now))
			assert.Equal(t, tc.left, e.ages(t, "audit_event", &e.a))
			if name != "control" {
				assert.Zero(t, e.gapCount(t, e.a))
			}
			e.runOrgs(t, 0)
			e.left(t, e.a, 5)
			assert.EqualValues(t, 1, e.gaps(t, e.a)[key(sink, "audit")].Count)
			assert.Equal(t, 1, e.gapCount(t, e.a))
		})
	}
}
