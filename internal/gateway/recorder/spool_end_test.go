package recorder_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/gateway/secrets"
)

// resultUploader keeps the result of every delivered end.
type resultUploader struct {
	*fakeUploader
	mu      sync.Mutex
	results map[uuid.UUID]*recorder.SessionResult
}

func (u *resultUploader) EndSession(ctx context.Context, id uuid.UUID, reason string, c *gatewayv1.SessionCounters, r *recorder.SessionResult) error {
	u.mu.Lock()
	u.results[id] = r
	u.mu.Unlock()
	return u.fakeUploader.EndSession(ctx, id, reason, c, r)
}

func (u *resultUploader) result(id uuid.UUID) *recorder.SessionResult {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.results[id]
}

// end.json keeps the credential references a session resolved, with their
// refusal texts, across a restart; it holds where they point, never a value.
func TestSpoolEndKeepsSecretFetches(t *testing.T) {
	dir := t.TempDir()
	down := &fakeUploader{}
	down.down.Store(true)
	old := openSpool(t, dir, down, 0)
	id := uuid.New()
	fetches := []secrets.Fetch{
		{Store: "main", Mount: "secret", Path: "app"},
		{Store: "main", Mount: "kv", Path: "db/admin", Version: 3, Error: "credential store unavailable"},
	}
	require.NoError(t, old.End(id, "error", nil, &recorder.SessionResult{SecretFetches: fetches}))
	root, err := os.OpenRoot(dir)
	require.NoError(t, err)
	defer root.Close()
	got, err := root.ReadFile(filepath.Join(id.String(), "end.json"))
	require.NoError(t, err)
	require.Contains(t, string(got), `"secret_fetches":[{"store":"main","mount":"secret","path":"app"},`+
		`{"store":"main","mount":"kv","path":"db/admin","version":3,"error":"credential store unavailable"}]`)

	up := &resultUploader{fakeUploader: &fakeUploader{}, results: map[uuid.UUID]*recorder.SessionResult{}}
	runSpool(t, openSpool(t, dir, up, 0))
	require.Eventually(t, func() bool { return up.result(id) != nil }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, fetches, up.result(id).SecretFetches)
}

// PendingEnds lists undelivered ends in ascending id order, whatever order
// they were ended in.
func TestSpoolPendingEndsAscending(t *testing.T) {
	down := &fakeUploader{}
	down.down.Store(true)
	sp := openSpool(t, t.TempDir(), down, 0)
	ids := make([]uuid.UUID, 5)
	for i := range ids {
		ids[i] = uuid.New()
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return bytes.Compare(b[:], a[:]) }) // descending
	for _, id := range ids {
		require.NoError(t, sp.End(id, "error", nil, nil))
	}
	slices.Reverse(ids)
	require.Equal(t, ids, sp.PendingEnds())
}
