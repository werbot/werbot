package session

import (
	"context"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
)

func TestRecordingRetentionSchedule(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	assert.Equal(t, t0.Add(24*time.Hour), recordingRetentionSchedule.Next(t0))
}

// ApplyRecordingRetentionTurns is ApplyRecordingRetention with limit for the
// turn of an organization, for tests.
func ApplyRecordingRetentionTurns(ctx context.Context, pool *pgxpool.Pool, store RecordingStore, keep PlanKeep, limit time.Duration) (int, error) {
	return (&retentionPass{pool: pool, store: store, keep: keep, now: time.Now(), limit: limit}).run(ctx)
}
