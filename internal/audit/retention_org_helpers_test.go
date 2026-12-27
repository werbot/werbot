package audit_test

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/sdk/recordings"
)

const day = 24 * time.Hour

// orgPlans are the plans of a test: how long an organization keeps its
// events, or the error of its plan. It counts the questions.
type orgPlans struct {
	mu    sync.Mutex
	days  map[uuid.UUID]int
	errs  map[uuid.UUID]error // of the question
	inTx  map[uuid.UUID]error // of the answer inside the transaction
	asked map[uuid.UUID]int
}

func newOrgPlans() *orgPlans {
	return &orgPlans{days: map[uuid.UUID]int{}, errs: map[uuid.UUID]error{}, inTx: map[uuid.UUID]error{}, asked: map[uuid.UUID]int{}}
}

func (p *orgPlans) keep(_ context.Context, org uuid.UUID) (func(context.Context, pgx.Tx, time.Duration) (time.Duration, error), error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked[org]++
	if err := p.errs[org]; err != nil {
		return nil, err
	}
	d, err := time.Duration(p.days[org])*day, p.inTx[org]
	return func(_ context.Context, _ pgx.Tx, setting time.Duration) (time.Duration, error) {
		if err != nil {
			return d, err // the error counts, not the time beside it
		}
		if d == 0 || setting != 0 && setting < d {
			return setting, nil
		}
		return d, nil
	}, nil
}

// orgEnv is retEnv with months for the last days, two organizations and
// their plans.
type orgEnv struct {
	retEnv
	a, b  uuid.UUID
	plans *orgPlans
	now   time.Time
	holds []recordings.Window
}

func newOrgEnv(t *testing.T) *orgEnv {
	t.Helper()
	e := &orgEnv{retEnv: newRetEnv(t), plans: newOrgPlans(), now: time.Now()}
	for _, parent := range []string{"audit_event", "query_event"} {
		e.exec(t, "SELECT werbot_month_partitions($1, $2, $3)", parent, e.ago(120), e.now)
	}
	e.a, e.b = dbtest.Org(t, e.pool), dbtest.Org(t, e.pool)
	return e
}

func (e *orgEnv) ago(days int) time.Time { return e.now.Add(-time.Duration(days) * day) }

// events writes one row of org in both tables for each age in days.
func (e *orgEnv) events(t *testing.T, org uuid.UUID, days ...int) {
	t.Helper()
	for _, d := range days {
		e.auditAt(t, org, "member.invite", e.ago(d))
		e.queryAt(t, org, "query", e.ago(d))
	}
}

// ages returns the ages in days of the rows of org (nil: no organization)
// left in table, the oldest first; export.gap is not among them.
func (e *orgEnv) ages(t *testing.T, table string, org *uuid.UUID) []int {
	t.Helper()
	filter := map[string]string{"audit_event": " AND action = 'member.invite'", "query_event": ""}[table]
	rows, err := e.sys.Query(t.Context(), "SELECT created_at FROM "+table+" WHERE org_id IS NOT DISTINCT FROM $1"+filter+" ORDER BY created_at", org)
	require.NoError(t, err)
	at, err := pgx.CollectRows(rows, pgx.RowTo[time.Time])
	require.NoError(t, err)
	out := make([]int, len(at))
	for i, a := range at {
		out[i] = int(e.now.Sub(a).Round(day) / day)
	}
	return out
}

// left asserts the ages of the rows of org in both tables.
func (e *orgEnv) left(t *testing.T, org uuid.UUID, want ...int) {
	t.Helper()
	if want == nil {
		want = []int{}
	}
	for _, table := range []string{"audit_event", "query_event"} {
		require.Equal(t, want, e.ages(t, table, &org), table)
	}
}

// asHolds are Holds that ask windows both times, before a deletion and in it.
func asHolds(windows func(context.Context) ([]recordings.Window, error)) *audit.Holds {
	if windows == nil {
		return nil
	}
	return &audit.Holds{Windows: windows, Lock: func(ctx context.Context, _ pgx.Tx) ([]recordings.Window, error) { return windows(ctx) }}
}

func (e *orgEnv) retention(setting time.Duration) *audit.OrgRetention {
	holds := func(context.Context) ([]recordings.Window, error) { return e.holds, nil }
	return audit.NewOrgRetention(e.pool, setting, e.plans.keep, asHolds(holds), slog.New(slog.DiscardHandler))
}

var discard = slog.New(slog.DiscardHandler)

// withHolds is the retention by plan with holds.
func (e *orgEnv) withHolds(holds *audit.Holds) *audit.OrgRetention {
	return audit.NewOrgRetention(e.pool, 0, e.plans.keep, holds, discard)
}

func (e *orgEnv) runOrgs(t *testing.T, setting time.Duration) {
	t.Helper()
	require.NoError(t, e.retention(setting).Run(t.Context(), e.now))
}
