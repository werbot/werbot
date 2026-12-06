package modules

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/riverqueue/river"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/sdk"
)

// TestPeriodicRunsOnStart: a module periodic job runs once when its
// background starts, not only after its first interval (a daily job would
// otherwise wait a day after every restart).
func TestPeriodicRunsOnStart(t *testing.T) {
	pool, _ := dbtest.New(t)
	var runs atomic.Int32
	mod := sdk.Module{Name: "daily", Features: []sdk.Feature{sdk.FeatureSAML}, Init: func(_ context.Context, h sdk.Host) error {
		h.Jobs().AddWorker("daily.run", func(context.Context, json.RawMessage) error { runs.Add(1); return nil })
		h.Jobs().Periodic("daily.run", 24*time.Hour, nil)
		return nil
	}}
	logger := slog.New(slog.DiscardHandler)
	host := New(Config{Pool: pool, Logger: logger, Mutating: map[string]bool{}, Grant: granted.fn,
		Subscribe: func(string, string, func(context.Context, string)) {}}, []sdk.Module{mod})
	workers := river.NewWorkers()
	require.NoError(t, host.Init(t.Context(), http.NewServeMux(), workers))
	client, err := jobs.NewClient(pool, workers, nil, logger)
	require.NoError(t, err)
	require.NoError(t, client.Start(context.WithoutCancel(t.Context())))
	t.Cleanup(func() { _ = client.Stop(context.Background()) })

	require.NoError(t, host.Start(t.Context(), client))
	assert.Eventually(t, func() bool { return runs.Load() == 1 }, 10*time.Second, 50*time.Millisecond, "daily job ran on start")
}
