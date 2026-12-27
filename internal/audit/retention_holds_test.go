package audit_test

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/audit"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/recordings"
)

// TestAuditRetentionSkipsHeldWindows: a month whose range intersects a hold
// window of any organization stays in both tables; a holds error drops nothing.
func TestAuditRetentionSkipsHeldWindows(t *testing.T) {
	e := newRetEnv(t)
	for _, parent := range []string{"audit_event", "query_event"} {
		e.exec(t, "SELECT werbot_month_partitions($1, '2027-01-15+00', '2027-05-15+00')", parent)
	}
	now := time.Date(2027, 6, 15, 0, 0, 0, 0, time.UTC)
	window := recordings.Window{OrgID: uuid.New(),
		From: time.Date(2027, 3, 10, 0, 0, 0, 0, time.UTC), To: time.Date(2027, 3, 20, 0, 0, 0, 0, time.UTC)}
	run := func(holds func(context.Context) ([]recordings.Window, error)) error {
		return audit.NewRetention(e.pool, 720*time.Hour, asHolds(holds), metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Run(t.Context(), now)
	}

	failing := func(context.Context) ([]recordings.Window, error) { return nil, errors.New("db down") }
	require.ErrorContains(t, run(failing), "db down")
	for _, m := range []string{"202001", "202701", "202702", "202703", "202704"} {
		assert.True(t, e.exists(t, "audit_event_"+m), "a holds error drops nothing: %s", m)
	}

	require.NoError(t, run(func(context.Context) ([]recordings.Window, error) { return []recordings.Window{window}, nil }))
	for _, parent := range []string{"audit_event", "query_event"} {
		assert.True(t, e.exists(t, parent+"_202703"), "the held month stays")
		for _, m := range []string{"202001", "202701", "202702", "202704"} {
			assert.False(t, e.exists(t, parent+"_"+m), "%s_%s dropped", parent, m)
		}
		assert.True(t, e.exists(t, parent+"_202705"), "within the retention")
	}

	require.NoError(t, run(nil))
	assert.False(t, e.exists(t, "audit_event_202703"), "released: the next run drops it")
}

// TestAuditRetentionHoldBounds: a window keeps every month it touches, a
// window crossing a month end keeps both months, and a zero From or To is an
// open bound.
func TestAuditRetentionHoldBounds(t *testing.T) {
	day := func(m time.Month, d int) time.Time { return time.Date(2027, m, d, 0, 0, 0, 0, time.UTC) }
	for name, tc := range map[string]struct {
		window recordings.Window
		kept   []string
	}{
		"across a month end": {recordings.Window{From: day(3, 25), To: day(4, 3)}, []string{"202703", "202704"}},
		"open start":         {recordings.Window{To: day(2, 5)}, []string{"202701", "202702"}},
		"open end":           {recordings.Window{From: day(3, 20)}, []string{"202703", "202704"}},
	} {
		t.Run(name, func(t *testing.T) {
			e := newRetEnv(t)
			e.exec(t, "SELECT werbot_month_partitions('audit_event', '2027-01-15+00', '2027-05-15+00')")
			holds := func(context.Context) ([]recordings.Window, error) { return []recordings.Window{tc.window}, nil }
			require.NoError(t, audit.NewRetention(e.pool, 720*time.Hour, asHolds(holds), metrics.NewRegistry(), slog.New(slog.DiscardHandler)).Run(t.Context(), day(6, 15)))
			for _, m := range []string{"202701", "202702", "202703", "202704"} {
				assert.Equal(t, slices.Contains(tc.kept, m), e.exists(t, "audit_event_"+m), m)
			}
		})
	}
}
