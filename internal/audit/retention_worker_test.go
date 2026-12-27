package audit

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
)

// workRetention runs the audit.retention worker over an organization with one
// audit event of last month and one of January 2020, whose plan keeps a day.
// It reports what is left.
func workRetention(t *testing.T, setting time.Duration, keep func(PlanKeep) PlanKeep) (events int, january bool) {
	t.Helper()
	pool, _ := dbtest.New(t)
	sys, org := dbtest.SystemPool(t, pool), dbtest.Org(t, pool)
	exec := func(sql string, args ...any) {
		_, err := sys.Exec(t.Context(), sql, args...)
		require.NoError(t, err)
	}
	old, now := time.Date(2020, 1, 10, 0, 0, 0, 0, time.UTC), time.Now()
	exec("SELECT werbot_month_partitions('audit_event', $1, $1)", old)
	exec("SELECT werbot_month_partitions('audit_event', $1, $2)", now.Add(-20*day), now)
	for _, at := range []time.Time{old, now.Add(-20 * day)} {
		exec("INSERT INTO audit_event (org_id, actor_kind, action, created_at) VALUES ($1, 'system', 'member.invite', $2)", org, at)
	}
	aDay := func(context.Context, uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), error) {
		return func(context.Context, pgx.Tx, time.Duration) (time.Duration, error) { return day, nil }, nil
	}
	logger := slog.New(slog.DiscardHandler)
	w := &retentionWorker{r: NewRetention(pool, setting, nil, metrics.NewRegistry(), logger), orgs: NewOrgRetention(pool, setting, keep(aDay), nil, logger)}
	require.NoError(t, w.Work(t.Context(), &river.Job[RetentionArgs]{}))
	return leftOf(t, pool)
}

func leftOf(t *testing.T, pool *pgxpool.Pool) (events int, january bool) {
	t.Helper()
	require.NoError(t, dbx.System(t.Context(), pool, dbx.ReasonRetention, func(tx pgx.Tx) error {
		return tx.QueryRow(t.Context(), `SELECT count(*), to_regclass('audit_event_202001') IS NOT NULL
			FROM audit_event WHERE action = 'member.invite'`).Scan(&events, &january)
	}))
	return events, january
}

// TestOrgRetentionWithoutInstallationRetention: the job applies the plans when
// WERBOT_AUDIT_RETENTION is 0 and drops no month then.
func TestOrgRetentionWithoutInstallationRetention(t *testing.T) {
	events, january := workRetention(t, 0, func(k PlanKeep) PlanKeep { return k })
	assert.Zero(t, events)
	assert.True(t, january, "the months stay")
}

// TestRetentionWorkerBoth: with a retention of the installation the job does
// both, and a plan that is not known stops only the organization. The
// organizations get 6 of the 9 minutes.
func TestRetentionWorkerBoth(t *testing.T) {
	events, january := workRetention(t, 300*day, func(k PlanKeep) PlanKeep { return k })
	assert.Zero(t, events)
	assert.False(t, january)

	var left time.Duration
	events, january = workRetention(t, 300*day, func(PlanKeep) PlanKeep {
		return func(ctx context.Context, _ uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), error) {
			at, _ := ctx.Deadline()
			left = time.Until(at)
			return nil, errors.New("source down")
		}
	})
	assert.Equal(t, 1, events, "the event of January goes with its month")
	assert.False(t, january)
	assert.InDelta(t, orgTurnLimit, left, float64(10*time.Second))
	assert.Less(t, orgRetentionBudget+2*time.Minute, (&retentionWorker{}).Timeout(nil), "time is left for the months")
}
