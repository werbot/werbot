package audit_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestOrgRetentionHoldSetDuringDelete: a hold of A that is set while the rows
// of a day are deleted brings them back when it protects them, and export.gap
// is not told; so do windows that cannot be read again. Any other hold lets
// the day go. B is not held back, and the next run without the hold deletes.
func TestOrgRetentionHoldSetDuringDelete(t *testing.T) {
	kept, gone := []int{60, 50, 5}, []int{5}
	for name, tc := range map[string]struct {
		second func(e *orgEnv) ([]recordings.Window, error) // read after the first DELETE
		left   []int
	}{
		"control":    {func(*orgEnv) ([]recordings.Window, error) { return nil, nil }, gone},
		"everything": {func(e *orgEnv) ([]recordings.Window, error) { return []recordings.Window{{OrgID: e.a}}, nil }, kept},
		"the deleted day": {func(e *orgEnv) ([]recordings.Window, error) {
			return []recordings.Window{{OrgID: e.a, From: e.ago(61), To: e.ago(59)}}, nil
		}, kept},
		"no organization": {func(e *orgEnv) ([]recordings.Window, error) { return []recordings.Window{{From: e.ago(61)}}, nil }, kept},
		"unreadable":      {func(*orgEnv) ([]recordings.Window, error) { return nil, errors.New("db down") }, kept},
		"a later day": {func(e *orgEnv) ([]recordings.Window, error) {
			return []recordings.Window{{OrgID: e.a, From: e.ago(20)}}, nil
		}, gone},
		"of B": {func(e *orgEnv) ([]recordings.Window, error) {
			return []recordings.Window{{OrgID: e.b, From: e.ago(20)}}, nil
		}, gone},
	} {
		t.Run(name, func(t *testing.T) {
			e := newOrgEnv(t)
			sink := e.sink(t, e.a, "s", true, "audit")
			e.events(t, e.a, 60, 50, 5)
			e.events(t, e.b, 60, 5)
			e.plans.days[e.a] = 30
			reads := 0
			holds := func(context.Context) ([]recordings.Window, error) {
				if reads++; reads == 1 {
					return nil, nil
				}
				return tc.second(e)
			}
			run := func() {
				require.NoError(t, audit.NewOrgRetention(e.pool, 0, e.plans.keep, holds, slog.New(slog.DiscardHandler)).Run(t.Context(), e.now))
			}
			run()
			e.left(t, e.a, tc.left...)
			e.left(t, e.b, 60, 5)
			if len(tc.left) > 1 {
				assert.Zero(t, e.gapCount(t, e.a))
			}
			e.runOrgs(t, 0)
			e.left(t, e.a, 5)
			assert.EqualValues(t, 2, e.gaps(t, e.a)[key(sink, "audit")].Count)
			assert.Equal(t, 1, e.gapCount(t, e.a))

			e.plans.days[e.b], reads = 30, 0
			tc.second = func(e *orgEnv) ([]recordings.Window, error) { return []recordings.Window{{OrgID: e.a}}, nil }
			run()
			e.left(t, e.b, 5)
		})
	}
}

// TestOrgRetentionHoldSetLateIngest: a hold set during the DELETE also
// protects a query that ran within it and was written after its end.
func TestOrgRetentionHoldSetLateIngest(t *testing.T) {
	e := newOrgEnv(t)
	e.exec(t, "INSERT INTO query_event (org_id, session_id, t, kind, created_at) VALUES ($1, uuidv7(), $2, 'query', $3)", e.a, e.ago(80), e.ago(60))
	e.plans.days[e.a] = 30
	reads := 0
	holds := func(context.Context) ([]recordings.Window, error) {
		if reads++; reads <= 2 { // both tables, before their DELETE: audit_event has no row
			return nil, nil
		}
		return []recordings.Window{{OrgID: e.a, From: e.ago(90), To: e.ago(70)}}, nil
	}
	require.NoError(t, audit.NewOrgRetention(e.pool, 0, e.plans.keep, holds, slog.New(slog.DiscardHandler)).Run(t.Context(), e.now))
	assert.Len(t, e.ages(t, "query_event", &e.a), 1)
	e.runOrgs(t, 0)
	assert.Empty(t, e.ages(t, "query_event", &e.a))
}

// TestOrgRetentionHoldsSmallPool: the windows are read again on a second
// connection. A pool of two has it; a pool of one does not, so the day is
// rolled back after a few seconds, with a warning, and the run ends.
func TestOrgRetentionHoldsSmallPool(t *testing.T) {
	for size, left := range map[int32][]int{1: {60, 5}, 2: {5}} {
		e := newOrgEnv(t)
		e.events(t, e.a, 60, 5)
		e.plans.days[e.a] = 30
		cfg := e.pool.Config()
		cfg.MaxConns = size
		small, err := pgxpool.NewWithConfig(t.Context(), cfg)
		require.NoError(t, err)
		t.Cleanup(small.Close)
		var logs bytes.Buffer
		holds := func(ctx context.Context) ([]recordings.Window, error) { return nil, small.Ping(ctx) }
		start := time.Now()
		require.NoError(t, audit.NewOrgRetention(small, 0, e.plans.keep, holds, slog.New(slog.NewTextHandler(&logs, nil))).Run(t.Context(), e.now))
		assert.Less(t, time.Since(start), 30*time.Second, "not the minute of the turn")
		e.left(t, e.a, left...)
		if size == 1 {
			assert.Regexp(t, `level=WARN msg="audit retention: organization skipped" org_id=`+e.a.String()+` err=".*hold windows: .*deadline exceeded"`, logs.String())
		} else {
			assert.NotContains(t, logs.String(), "level=WARN")
		}
	}
}
