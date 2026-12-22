package session_test

import (
	"context"
	"io"
	"net/http"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session"
)

// watchedStore calls seen before each chunk that is read.
type watchedStore struct {
	session.RecordingStore
	seen func()
}

func (s watchedStore) Get(ctx context.Context, orgID, sessionID uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	s.seen()
	return s.RecordingStore.Get(ctx, orgID, sessionID, seq, version)
}

// TestReplayLeavesNoFile: the decrypted recording has no name on the disk, neither
// while it is read nor while it is sent, so a server that is killed leaves nothing.
func TestReplayLeavesNoFile(t *testing.T) {
	e, _ := finishedEnv(t)
	tmp, looks := t.TempDir(), 0
	t.Setenv("TMPDIR", tmp)
	noFile := func() {
		looks++
		entries, err := os.ReadDir(tmp)
		assert.NoError(t, err)
		assert.Empty(t, entries)
	}
	e.rec = session.NewRecordings(e.pool, session.StaticStores(watchedStore{e.store, noFile}, "fs"), e.keys, e.signer, nil, nil)
	w := e.replay(t, e.as(e.f.OwnerID), castPath(e.sid))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, "chunk-0chunk-1chunk-2", w.Body.String())
	assert.Equal(t, 3, looks)
	noFile()

	t.Setenv("TMPDIR", tmp+"/none")
	w = e.replay(t, e.as(e.f.OwnerID), castPath(e.sid))
	require.Equal(t, http.StatusInternalServerError, w.Code, "control: the file would be in that directory")
}
