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

	"github.com/werbot/werbot/internal/platform/jobs"
)

// TestRecordingLockTimeout: a recording of many objects has more time than the
// minute of River, and River never takes a live job for stuck.
func TestRecordingLockTimeout(t *testing.T) {
	limit := (&recordingLockWorker{}).Timeout(nil)
	assert.Greater(t, limit, 5*time.Minute)
	assert.Less(t, limit, jobs.RescueStuckJobsAfter)
}

// WorkRecordingLockAttempt runs the attempt-th of 25 attempts of the
// recording.lock job of a recording, for tests.
func WorkRecordingLockAttempt(ctx context.Context, pool *pgxpool.Pool, stores Stores, locks *Locks, orgID, sessionID uuid.UUID, attempt int) error {
	w := &recordingLockWorker{chunkAccess: chunkAccess{stores: stores}, pool: pool, locks: locks}
	return w.Work(ctx, &river.Job[RecordingLockArgs]{JobRow: &rivertype.JobRow{Attempt: attempt, MaxAttempts: 25},
		Args: RecordingLockArgs{OrgID: orgID, SessionID: sessionID}})
}

// RecordingLockWork is recording.lock of one server, for tests: run works a recording
// once.
func RecordingLockWork(pool *pgxpool.Pool, stores Stores, locks *Locks) (run func(ctx context.Context, orgID, sessionID uuid.UUID) error) {
	w := &recordingLockWorker{chunkAccess: chunkAccess{stores: stores}, pool: pool, locks: locks}
	return func(ctx context.Context, orgID, sessionID uuid.UUID) error {
		return w.Work(ctx, &river.Job[RecordingLockArgs]{JobRow: &rivertype.JobRow{}, Args: RecordingLockArgs{OrgID: orgID, SessionID: sessionID}})
	}
}
