package modules

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/limits"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk"
)

const day = 24 * time.Hour

// keeps is a plan with an audit retention of days.
func keeps(days int64) sdk.Plan {
	return sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitAuditRetentionDays: days}}
}

// TestLimitsAuditRetention: each organization gets the shorter of the setting
// of the installation and its own plan; 0 is for ever.
func TestLimitsAuditRetention(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{})
	for _, c := range []struct {
		name         string
		setting      time.Duration
		plan         sdk.Plan // of A; B has 90 days
		wantA, wantB time.Duration
	}{
		{"shorter plan", 365 * day, keeps(30), 30 * day, 90 * day},
		{"longer plan", 60 * day, keeps(400), 60 * day, 60 * day},
		{"plan without the limit", 365 * day, sdk.Plan{Limits: map[sdk.Limit]int64{sdk.LimitRecordingRetentionDays: 7}}, 365 * day, 90 * day},
		{"installation keeps for ever", 0, keeps(30), 30 * day, 90 * day},
		{"no retention at all", 0, sdk.Plan{}, 0, 90 * day},
		{"plan below a day", 365 * day, keeps(0), 365 * day, 90 * day},
	} {
		t.Run(c.name, func(t *testing.T) {
			src.set(plans, a, c.plan)
			src.set(plans, b, keeps(90))
			l := keepHost(t, Config{Pool: pool, Plans: plans, Limits: limits.New(plans), AuditRetention: c.setting}, sdk.Module{Name: "t"}).Limits()
			for org, want := range map[uuid.UUID]time.Duration{a: c.wantA, b: c.wantB} {
				got, err := l.AuditRetention(t.Context(), org)
				require.NoError(t, err)
				assert.Equal(t, want, got)
			}
		})
	}

	free := keepHost(t, Config{Pool: pool, AuditRetention: 365 * day}, sdk.Module{Name: "t"}).Limits()
	got, err := free.AuditRetention(t.Context(), a)
	require.NoError(t, err)
	assert.Equal(t, 365*day, got, "a host without limits")
}

// TestLimitsAuditRetentionPlanUnknown: without an answer of the source now
// there is no retention, whatever was known before; the plan of another
// organization does not help.
func TestLimitsAuditRetentionPlanUnknown(t *testing.T) {
	pool, _ := dbtest.New(t)
	a, b := dbtest.Org(t, pool), dbtest.Org(t, pool)
	plans, src := planned(t, map[uuid.UUID]sdk.Plan{a: keeps(30), b: keeps(90)})
	for _, setting := range []time.Duration{0, 365 * day} {
		l := keepHost(t, Config{Pool: pool, Plans: plans, Limits: limits.New(plans), AuditRetention: setting}, sdk.Module{Name: "t"}).Limits()
		src.err = nil
		got, err := l.AuditRetention(t.Context(), a)
		require.NoError(t, err, "positive control")
		require.Equal(t, 30*day, got)
		_, known := plans.Get(t.Context(), a)
		require.True(t, known, "the plan of A is cached, that of B was never asked for")

		src.err = errors.New("dsn postgres://secret")
		for _, org := range []uuid.UUID{a, b} {
			_, err = l.AuditRetention(t.Context(), org)
			require.ErrorIs(t, err, limits.ErrPlanUnconfirmed)
			require.NotContains(t, err.Error(), "secret")
		}
	}

	src.err = nil
	l := keepHost(t, Config{Pool: pool, Plans: plans, Limits: limits.New(plans)}, sdk.Module{Name: "t"}).Limits()
	asked := src.calls
	_, err := l.AuditRetention(t.Context(), uuid.Nil)
	require.ErrorIs(t, err, dbx.ErrNoOrg)
	assert.Equal(t, asked, src.calls, "no plan is asked for without an organization")

	ended, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = l.AuditRetention(ended, a) // last: the question to the source may outlive the call
	require.Error(t, err, "the caller gave up")

	free := keepHost(t, Config{Pool: pool}, sdk.Module{Name: "t"}).Limits()
	_, err = free.AuditRetention(ended, a)
	require.ErrorIs(t, err, context.Canceled, "no source to fail: the error of the transaction")
}

// TestLimitsAuditRetentionAsksFirst: every call asks the source, and before it
// holds a connection: the source may need one of the same pool.
func TestLimitsAuditRetentionAsksFirst(t *testing.T) {
	pool, _ := dbtest.New(t)
	src := &poolSource{pool: pool}
	plans := limits.NewPlans(slog.New(slog.DiscardHandler))
	require.NoError(t, plans.SetSource(src))
	org := dbtest.Org(t, pool)
	l := keepHost(t, Config{Pool: pool, Plans: plans, Limits: limits.New(plans)}, sdk.Module{Name: "t"}).Limits()
	for range 2 {
		_, err := l.AuditRetention(t.Context(), org)
		require.NoError(t, err)
	}
	assert.Equal(t, []int32{0, 0}, src.inUse)
}
