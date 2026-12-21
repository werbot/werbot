package limits

import (
	"math"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/sdk"
)

var retentionLimits = []sdk.Limit{sdk.LimitAuditRetentionDays, sdk.LimitRecordingRetentionDays}

// retention is Org.Retention of l for orgID.
func (e *env) retention(t *testing.T, orgID uuid.UUID, l sdk.Limit, setting time.Duration) (keep time.Duration) {
	t.Helper()
	org := e.svc.For(t.Context(), orgID)
	require.NoError(t, e.inOrg(t, orgID, func(tx pgx.Tx) (err error) {
		keep, err = org.Retention(t.Context(), tx, l, setting)
		return err
	}))
	return keep
}

func TestRetention(t *testing.T) {
	e := newEnv(t)
	for _, l := range retentionLimits {
		t.Run(string(l), func(t *testing.T) {
			e.limit(e.a.ID, l, 30)
			assert.Equal(t, 720*time.Hour, e.retention(t, e.a.ID, l, 0))
			assert.Equal(t, 30*day, e.retention(t, e.a.ID, l, 90*day))
			assert.Equal(t, 10*day, e.retention(t, e.a.ID, l, 10*day))
			for _, setting := range []time.Duration{0, 90 * day} {
				assert.Equal(t, setting, e.retention(t, e.b.ID, l, setting), "B has no limit")
				for _, days := range []int64{math.MaxInt64, math.MaxInt64/int64(day) + 1} {
					e.limit(e.a.ID, l, days)
					assert.Equal(t, setting, e.retention(t, e.a.ID, l, setting), "%d days", days)
				}
			}
		})
	}
	assert.Zero(t, e.logs.count("plan retention ignored"))
}

// TestRetentionIgnoresBadValue: a retention below 1 day, from the plan or
// org_limit, never shortens the setting; the other source still applies. Each
// organization gets one warning per limit.
func TestRetentionIgnoresBadValue(t *testing.T) {
	e := newEnv(t)
	for i, l := range retentionLimits {
		t.Run(string(l), func(t *testing.T) {
			for _, setting := range []time.Duration{0, 90 * day} {
				for _, days := range []int64{0, -1} {
					e.limit(e.a.ID, l, days)
					assert.Equal(t, setting, e.retention(t, e.a.ID, l, setting), "plan %d", days)
				}
				e.noLimit(e.a.ID)
				e.own(t, e.a.ID, l, new(int64(0)))
				assert.Equal(t, setting, e.retention(t, e.a.ID, l, setting), "org_limit 0")
				e.limit(e.a.ID, l, 30)
				assert.Equal(t, 30*day, e.retention(t, e.a.ID, l, setting), "org_limit 0, plan 30")
				e.limit(e.a.ID, l, 0)
				e.own(t, e.a.ID, l, new(int64(30)))
				assert.Equal(t, 30*day, e.retention(t, e.a.ID, l, setting), "plan 0, org_limit 30")
				e.own(t, e.a.ID, l, nil)
			}
			warning := func(orgID uuid.UUID) string {
				return `msg="plan retention ignored" org_id=` + orgID.String() + " limit=" + string(l)
			}
			assert.Equal(t, 1, e.logs.count(warning(e.a.ID)+" value=0"))
			e.limit(e.b.ID, l, -1)
			assert.Equal(t, 90*day, e.retention(t, e.b.ID, l, 90*day))
			assert.Equal(t, 1, e.logs.count(warning(e.b.ID)+" value=-1"))
			assert.Equal(t, 2*(i+1), e.logs.count("plan retention ignored"))
		})
	}
}
