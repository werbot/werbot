package audit

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/sdk/recordings"
)

var errLockTimeout = &pgconn.PgError{Code: lockNotAvailable}

// TestRetryLock: a lock timeout is retried after 100 ms, 200 ms, 400 ms …
// up to 5 s; another error ends it, and so does the end of ctx.
func TestRetryLock(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		start, calls := time.Now(), 0
		require.NoError(t, retryLock(t.Context(), func() error {
			if calls++; calls <= 7 {
				return errLockTimeout
			}
			return nil
		}))
		assert.Equal(t, 8, calls)
		assert.Equal(t, (100+200+400+800+1600+3200+5000)*time.Millisecond, time.Since(start))

		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err := retryLock(ctx, func() error { return errLockTimeout })
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.ErrorIs(t, err, errLockTimeout)
	})
}

func TestDailySchedule(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, t0.Add(24*time.Hour), dailySchedule.Next(t0))
}

// The audit.retention run outlasts a DETACH … CONCURRENTLY wait (statement
// timeout 30 s, retried on lock timeouts) and ends before River could rescue
// it as stuck.
func TestRetentionWorkerTimeout(t *testing.T) {
	d := (&retentionWorker{}).Timeout(nil)
	assert.Greater(t, d, 30*time.Second)
	assert.Less(t, d, jobs.RescueStuckJobsAfter)
}

// TestWithout: a hold of another organization or with another start or end than one that is
// known is a new one, else what it holds would go.
func TestWithout(t *testing.T) {
	at := func(d int) time.Time { return time.Date(2027, 3, d, 0, 0, 0, 0, time.UTC) }
	seen := recordings.Window{OrgID: uuid.New(), From: at(5), To: at(10)}
	added := []recordings.Window{
		{OrgID: uuid.New(), From: seen.From, To: seen.To},
		{OrgID: seen.OrgID, From: at(4), To: seen.To},
		{OrgID: seen.OrgID, From: seen.From, To: at(11)},
		{OrgID: seen.OrgID, From: seen.From},
	}
	same := recordings.Window{OrgID: seen.OrgID, From: seen.From.In(time.FixedZone("", 3600)), To: seen.To}
	assert.Equal(t, added, without(append([]recordings.Window{same}, added...), []recordings.Window{seen}))
}
