package orglife

import (
	"bytes"
	"log/slog"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/tenancy"
)

// client is a River client with the orglife.reseal worker, not started.
func (r *rig) client(t testing.TB, keys *orgkey.Keys, logger *slog.Logger) *river.Client[pgx.Tx] {
	t.Helper()
	workers := river.NewWorkers()
	RegisterReseal(workers, r.pool, keys, logger)
	c, err := jobs.NewClient(r.pool, workers, nil, logger, tenancy.Middleware(tenancy.SystemJobs, logger))
	require.NoError(t, err)
	return c
}

func (r *rig) resealedKeyID(t testing.TB) string {
	t.Helper()
	return one[string](t, r, "SELECT coalesce(resealed_key_id, '') FROM installation")
}

// work runs the job of org as River does, attempt being its number.
func (r *rig) work(t testing.TB, keys *orgkey.Keys, org uuid.UUID, attempt int, log *bytes.Buffer) error {
	t.Helper()
	w := &resealWorker{pool: r.pool, keys: keys, logger: slog.New(slog.NewTextHandler(log, nil))}
	return w.Work(t.Context(), &river.Job[ResealArgs]{JobRow: &rivertype.JobRow{Attempt: attempt}, Args: ResealArgs{Org: org}})
}

func (r *rig) queued(t testing.TB) (out []string) {
	t.Helper()
	rows, err := r.sys.Query(t.Context(), "SELECT (args->>'org_id') || ' ' || state FROM river_job WHERE kind = 'orglife.reseal' ORDER BY id")
	require.NoError(t, err)
	out, err = pgx.CollectRows(rows, pgx.RowTo[string])
	require.NoError(t, err)
	return out
}
