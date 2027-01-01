package audit_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/orglife"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/recordings"
)

// holdTable makes the table of the module worm and returns Holds that read it. before
// and locked, if any, run in the deletion: right before and right after the holds are locked.
func (e retEnv) holdTable(t *testing.T, before, locked func(ctx context.Context, tx pgx.Tx)) *audit.Holds {
	t.Helper()
	_, err := e.owner.Exec(t.Context(), `CREATE TABLE ee_legal_hold (org_id uuid NOT NULL REFERENCES organization ON DELETE CASCADE,
			from_ts timestamptz NOT NULL, to_ts timestamptz NOT NULL, released_at timestamptz);
		SELECT werbot_org_rls('ee_legal_hold')`)
	require.NoError(t, err)
	return &audit.Holds{
		Windows: func(ctx context.Context) (windows []recordings.Window, err error) {
			err = dbx.System(ctx, e.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
				windows, err = orglife.HoldWindows(ctx, tx)
				return err
			})
			return windows, err
		},
		Lock: func(ctx context.Context, tx pgx.Tx) ([]recordings.Window, error) {
			if before != nil {
				before(ctx, tx)
			}
			windows, err := orglife.LockHoldWindows(ctx, tx)
			if locked != nil && err == nil {
				locked(ctx, tx)
			}
			return windows, err
		},
	}
}

const setHold = "INSERT INTO ee_legal_hold (org_id, from_ts, to_ts) VALUES ($1, $2, $3)"

// only drops every month that comes before table in a run (ListMonthTables goes by the
// name), so that the run meets table first, whatever day it is.
func (e retEnv) only(t *testing.T, table string) {
	t.Helper()
	e.exec(t, `SELECT werbot_drop_month_partition(relname::text) FROM pg_class WHERE relkind = 'r' AND relname ~ '^(audit|query)_event_[0-9]{6}$'
		AND relname < $1`, table)
}

// attached reports whether table is a partition.
func (e retEnv) attached(t *testing.T, table string) (yes bool) {
	t.Helper()
	require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT EXISTS (SELECT 1 FROM pg_inherits WHERE inhrelid = to_regclass($1) AND NOT inhdetachpending)", table).Scan(&yes))
	return yes
}

// TestRetentionHoldSetDuringDetach: a hold that is set after the search and before the
// drop saves the month, which is a partition again with the rows of everybody.
func TestRetentionHoldSetDuringDetach(t *testing.T) {
	e, a, b := newLateEnv(t)
	for _, org := range []uuid.UUID{a, b} {
		lateKinds["query"](t, e, org, in2035(3, 9), in2035(4, 2))
	}
	holds := e.holdTable(t, nil, nil)
	reg := metrics.NewRegistry()
	e.only(t, "query_event_203504")
	reader := e.hold(t, "SELECT 1 FROM query_event LIMIT 1")
	done := make(chan error, 1)
	go func() { done <- e.runIn2035(context.Background(), holds, reg) }()
	e.waitLock(t, `ALTER TABLE % DETACH PARTITION "query_event_203504"%`, "the search is over")
	e.exec(t, setHold, a, in2035(3, 1), in2035(3, 10))
	require.NoError(t, reader.Rollback(t.Context()))
	wait(t, done)
	assert.Equal(t, 1, e.late(t, a))
	assert.Equal(t, 1, e.late(t, b))
	assert.True(t, e.attached(t, "query_event_203504"))
	assert.Equal(t, "1", keptMonths(reg, "held"))
	assert.False(t, e.exists(t, "query_event_203505"), "the next month goes")

	e.exec(t, "UPDATE ee_legal_hold SET released_at = now()")
	require.NoError(t, e.runIn2035(t.Context(), holds, reg))
	assert.False(t, e.exists(t, "query_event_203504"))
}

// TestRetentionHoldWaitsForDrop: whoever sets, widens or takes back the release of a
// hold while a month is dropped waits for the end of it, and not longer than a second.
// The same goes for a day of an organization.
func TestRetentionHoldWaitsForDrop(t *testing.T) {
	changes := map[string]string{
		"set":     setHold,
		"widened": "UPDATE ee_legal_hold SET from_ts = $2, to_ts = $3 WHERE org_id = $1",
		"back":    "UPDATE ee_legal_hold SET released_at = NULL, from_ts = $2, to_ts = $3 WHERE org_id = $1",
	}
	for name, sql := range changes {
		for _, byPlan := range []bool{false, true} {
			e := newOrgEnv(t)
			for _, org := range []uuid.UUID{e.a, e.b} {
				lateKinds["query"](t, e.retEnv, org, e.ago(100), e.ago(75))
			}
			e.plans.days[e.a] = 30
			waited := make(chan time.Duration, 1)
			var once bool
			holds := e.holdTable(t, nil, func(ctx context.Context, _ pgx.Tx) {
				if once {
					return
				}
				once = true
				go func() {
					start := time.Now()
					_, err := e.sys.Exec(context.WithoutCancel(ctx), sql, e.a, e.ago(110), e.ago(90))
					assert.NoError(t, err)
					waited <- time.Since(start)
				}()
				e.waitLock(t, sql, "the change waits for the deletion")
			})
			table := "query_event_" + e.ago(75).UTC().Format("200601")
			e.only(t, table)
			switch name { // a hold of A that covers nothing yet
			case "widened":
				e.exec(t, setHold, e.a, e.ago(10), e.ago(9))
			case "back":
				e.exec(t, setHold, e.a, e.ago(110), e.ago(90))
				e.exec(t, "UPDATE ee_legal_hold SET released_at = now()")
			}
			if byPlan {
				require.NoError(t, e.withHolds(holds).Run(t.Context(), e.now))
			} else {
				require.NoError(t, audit.NewRetention(e.pool, 720*time.Hour, holds, metrics.NewRegistry(), discard).Run(t.Context(), e.now))
			}
			require.True(t, once)
			assert.Less(t, <-waited, time.Second, name)
			var active int
			require.NoError(t, e.sys.QueryRow(t.Context(), "SELECT count(*) FROM ee_legal_hold WHERE released_at IS NULL").Scan(&active))
			assert.Equal(t, 1, active, name)
			assert.Zero(t, e.late(t, e.a), "%s: it was gone before the hold", name)
			assert.Equal(t, byPlan, e.exists(t, table), name)
			assert.Equal(t, byPlan, e.late(t, e.b) == 1, name)
		}
	}
}

// TestRetentionHoldBeingSet: while somebody has a hold half set, the month and the day
// stay, the month is a partition again, and the operator sees why. Who sets the next
// hold does not wait for the retention longer than a second.
func TestRetentionHoldBeingSet(t *testing.T) {
	e := newOrgEnv(t)
	for _, org := range []uuid.UUID{e.a, e.b} {
		lateKinds["query"](t, e.retEnv, org, e.ago(100), e.ago(75))
		e.plans.days[org] = 30
	}
	table := "query_event_" + e.ago(75).UTC().Format("200601")
	var next time.Duration
	holds := e.holdTable(t, nil, nil)
	setter := e.hold(t, "LOCK TABLE ee_legal_hold IN ROW EXCLUSIVE MODE") // as an INSERT before its foreign key
	reg := metrics.NewRegistry()
	done := make(chan error, 1)
	go func() {
		done <- errors.Join(audit.NewRetention(e.pool, 720*time.Hour, holds, reg, discard).Run(context.Background(), e.now),
			e.withHolds(holds).Run(context.Background(), e.now))
	}()
	for range 20 {
		start := time.Now()
		e.exec(t, setHold, e.b, e.ago(2), e.ago(1))
		next = max(next, time.Since(start))
		time.Sleep(20 * time.Millisecond)
	}
	wait(t, done)
	assert.Less(t, next, 800*time.Millisecond)
	assert.True(t, e.attached(t, table))
	assert.Equal(t, 1, e.late(t, e.a))
	assert.Equal(t, 1, e.late(t, e.b))
	assert.NotEmpty(t, keptMonths(reg, "busy"))
	assert.Empty(t, keptMonths(reg, "timeout"))

	require.NoError(t, setter.Rollback(t.Context()))
	require.NoError(t, e.withHolds(holds).Run(t.Context(), e.now))
	assert.Zero(t, e.late(t, e.a)+e.late(t, e.b), "nothing covers it, so it goes")
}

// TestRetentionStopsBeforeDrop: the server stops, or loses its connection, when the month
// is detached and not dropped yet. Nothing is dropped and the month is a partition again.
func TestRetentionStopsBeforeDrop(t *testing.T) {
	for name, stop := range map[string]func(cancel context.CancelFunc, tx pgx.Tx){
		"server stops":    func(cancel context.CancelFunc, _ pgx.Tx) { cancel() },
		"connection lost": func(_ context.CancelFunc, tx pgx.Tx) { _ = tx.Conn().Close(context.Background()) },
	} {
		t.Run(name, func(t *testing.T) {
			e, a, b := newLateEnv(t)
			for _, org := range []uuid.UUID{a, b} {
				e.auditAt(t, org, "session.deny", jan10)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			holds := e.holdTable(t, func(_ context.Context, tx pgx.Tx) { stop(cancel, tx) }, nil)
			require.Error(t, e.runIn2035(ctx, holds, metrics.NewRegistry()))
			assert.True(t, e.attached(t, "audit_event_202001"))
			assert.Equal(t, 1, e.late(t, a))
			assert.Equal(t, 1, e.late(t, b))
		})
	}
}

// TestOrgRetentionHoldSetBeforeCommit: a hold that is set after the rows of a day were
// deleted brings them back, up to the lock before the commit, whether an event in it was
// written later or, by the clock of a gateway that is ahead, before it. B loses its rows.
func TestOrgRetentionHoldSetBeforeCommit(t *testing.T) {
	for name, tc := range map[string]struct{ at, from, to int }{
		"written later":  {80, 90, 70},
		"written before": {40, 50, 35},
	} {
		t.Run(name, func(t *testing.T) {
			e := newOrgEnv(t)
			for _, org := range []uuid.UUID{e.a, e.b} {
				e.deny(t, org, "session.deny", e.ago(tc.at), e.ago(60))
				e.plans.days[org] = 30
			}
			var once bool
			holds := e.holdTable(t, func(ctx context.Context, tx pgx.Tx) {
				var left int
				require.NoError(t, tx.QueryRow(ctx, "SELECT count(*) FROM audit_event WHERE org_id = $1", e.a).Scan(&left))
				if left == 0 && !once {
					once = true
					e.exec(t, setHold, e.a, e.ago(tc.from), e.ago(tc.to))
				}
			}, nil)
			require.NoError(t, e.withHolds(holds).Run(t.Context(), e.now))
			require.NoError(t, e.withHolds(holds).Run(t.Context(), e.now))
			require.True(t, once)
			assert.Equal(t, 1, e.late(t, e.a))
			assert.Zero(t, e.late(t, e.b))
		})
	}
}
