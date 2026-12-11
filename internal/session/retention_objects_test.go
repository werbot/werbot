package session_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
	"github.com/werbot/werbot/sdk/recordings"
)

// deleteLog records the objects of every Delete, then deletes them.
type deleteLog struct {
	session.RecordingStore
	objects []recordings.Object
}

func (s *deleteLog) Delete(ctx context.Context, org, sess uuid.UUID, objects []recordings.Object) error {
	s.objects = append(s.objects, objects...)
	return s.RecordingStore.Delete(ctx, org, sess, objects)
}

// TestRecordingRetentionDeletesRolledBackChunk: retention deletes chunks
// 0 … chunks by key, including chunk number chunks that an ingest whose
// transaction rolled back after its Put may have left.
func TestRecordingRetentionDeletesRolledBackChunk(t *testing.T) {
	e, _ := finishedEnv(t) // 3 chunks of e.sid
	e.exec(t, "UPDATE org_setting SET recording_retention = '1 day' WHERE org_id = $1", e.f.OrgID)
	e.exec(t, "UPDATE session SET ended_at = now() - interval '2 days', end_reason = 'closed' WHERE id = $1", e.sid)
	store := &deleteLog{RecordingStore: e.store}

	n, err := session.ApplyRecordingRetention(t.Context(), e.pool, store)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	var want []recordings.Object
	for seq := range 4 {
		want = append(want, recordings.Object{Key: session.ChunkKey(e.f.OrgID, e.sid, seq)})
	}
	assert.Equal(t, want, store.objects)
}
