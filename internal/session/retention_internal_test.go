package session

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/jobs"
)

func TestRecordingRetentionSchedule(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, t0.Add(24*time.Hour), recordingRetentionSchedule.Next(t0))
}

// TestRecordingRetentionTimeout: a pass has time for many silent buckets (two
// requests each), and River never takes a live one for stuck.
func TestRecordingRetentionTimeout(t *testing.T) {
	limit := (&recordingRetentionWorker{}).Timeout(nil)
	assert.Greater(t, limit, 40*2*ownRequestLimit)
	assert.Less(t, limit, jobs.RescueStuckJobsAfter)
}

// ApplyRecordingRetentionTurns is ApplyRecordingRetention with limit for the
// turn of an organization, for tests.
func ApplyRecordingRetentionTurns(ctx context.Context, pool *pgxpool.Pool, stores Stores, keys *orgkey.Keys, locks *Locks, keep PlanKeep, limit time.Duration) (int, error) {
	return (&retentionPass{chunkAccess: chunkAccess{stores, keys}, pool: pool, locks: locks, keep: keep, now: time.Now(), limit: limit}).run(ctx)
}

// WorkRecordingLock runs the recording.lock job of a recording once, for tests.
func WorkRecordingLock(ctx context.Context, pool *pgxpool.Pool, stores Stores, locks *Locks, orgID, sessionID uuid.UUID) error {
	w := &recordingLockWorker{chunkAccess: chunkAccess{stores: stores}, pool: pool, locks: locks}
	return w.Work(ctx, &river.Job[RecordingLockArgs]{JobRow: &rivertype.JobRow{}, Args: RecordingLockArgs{OrgID: orgID, SessionID: sessionID}})
}
