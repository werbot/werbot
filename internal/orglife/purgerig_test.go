package orglife

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertest"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/tenancy"
)

// Words of the log lines of a purge.
const (
	logStays   = "objects of old exports stay in their storage"
	logRemoved = "is not configured any more and keeps its object"
)

// purgeRig is a jobRig whose two pending exports have a job that waits.
type purgeRig struct {
	*jobRig
	client  *river.Client[pgx.Tx] // works no job
	exports *oldExports
}

func newPurgeRig(t *testing.T) *purgeRig {
	t.Helper()
	r := &purgeRig{jobRig: newJobRig(t)}
	r.exports = r.old(r.stores)
	r.client = r.purgeServer(t, r.stores)
	r.enqueue(t, r.client, r.ofA, jobs.QueueOrgExport)
	r.enqueue(t, r.client, r.ofB, jobs.QueueOrgExport)
	return r
}

func (r *purgeRig) old(stores *Stores) *oldExports {
	return &oldExports{pool: r.pool, stores: stores, logger: slog.New(slog.NewTextHandler(r.log, nil))}
}

// purgeServer is the River client of one more server, not started.
func (r *purgeRig) purgeServer(t *testing.T, stores *Stores) *river.Client[pgx.Tx] {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(r.log, nil))
	workers := river.NewWorkers()
	river.AddWorker(workers, r.jobRig.exports(stores))
	RegisterPurge(workers, r.pool, stores, PurgeDeps{}, logger)
	c, err := jobs.NewClient(r.pool, workers, nil, logger, tenancy.Middleware(tenancy.SystemJobs, logger))
	require.NoError(t, err)
	return c
}

func (r *purgeRig) purge(t *testing.T) {
	t.Helper()
	require.NoError(t, r.exports.purge(rivertest.WorkContext(t.Context(), r.client)))
}

// purgeOwn runs the orglife.purge_own job of tn.
func (r *purgeRig) purgeOwn(t *testing.T, tn dbtest.Tenant) {
	t.Helper()
	require.NoError(t, (&purgeOwnWorker{exports: r.exports}).Work(t.Context(), &river.Job[PurgeOwnArgs]{Args: PurgeOwnArgs{Org: tn.ID}}))
}

// made adds an export of tn in state status with its object in the storage kind;
// it expires after the interval left.
func (r *purgeRig) made(t *testing.T, tn dbtest.Tenant, kind, status, left string) ExportArgs {
	t.Helper()
	a := ExportArgs{Org: tn.ID, ExportID: uuid.New()}
	r.exec(t, `INSERT INTO org_export (org_id, id, status, store, enc_key, object_key, failure_code, expires_at)
		VALUES ($1, $2, $3, $4, 'org:00000000', $5, CASE $3 WHEN 'failed' THEN 'AccessDenied' END, now() + $6::interval)`,
		a.Org, a.ExportID, status, kind, place(a), left)
	b, err := r.stores.Bucket(t.Context(), a.Org, kind, 1)
	require.NoError(t, err)
	_, err = b.PutObject(t.Context(), exportKey(a), strings.NewReader("export of "+tn.Name))
	require.NoError(t, err)
	return a
}

// row is status, failure_code and whether the row has the place of an object.
func (r *purgeRig) row(t *testing.T, a ExportArgs) string {
	t.Helper()
	return one[string](t, r.rig, "SELECT concat_ws(' ', status, failure_code, CASE WHEN object_key IS NOT NULL THEN 'object' END) FROM org_export WHERE org_id = $1 AND id = $2",
		a.Org, a.ExportID)
}

// job adds an orglife.export job of a that began its last attempt ago.
func (r *purgeRig) job(t *testing.T, a ExportArgs, queue, state, ago string) {
	t.Helper()
	r.exec(t, `INSERT INTO river_job (kind, queue, state, args, max_attempts, attempt, attempted_at, finalized_at)
		VALUES ('orglife.export', $1, $2::text::river_job_state, jsonb_build_object('org_id', $3::text, 'export_id', $4::text), 5, 1, now() - $5::interval,
			CASE WHEN $2 IN ('completed', 'cancelled', 'discarded') THEN now() END)`, queue, state, a.Org.String(), a.ExportID.String(), ago)
}

// ownJobs counts the live orglife.purge_own jobs of tn.
func (r *purgeRig) ownJobs(t testing.TB, tn dbtest.Tenant) int {
	t.Helper()
	return one[int](t, r.rig, `SELECT count(*) FROM river_job WHERE kind = 'orglife.purge_own' AND queue = 'org_export_own' AND args->>'org_id' = $1
		AND finalized_at IS NULL`, tn.ID.String())
}

func (r *purgeRig) logged(line string) int { return strings.Count(r.log.String(), line) }

// installBucket names the field of failingStore.
type installBucket = recstore.Bucket

// failingStore refuses to delete below a prefix that names org. With over it ends
// the time of the caller and hangs until then.
type failingStore struct {
	installBucket
	org  string
	over context.CancelFunc
}

// WithPrefix keeps the wrapper: Stores asks for the prefix of sealed objects.
func (s failingStore) WithPrefix(prefix string) recstore.Bucket {
	s.installBucket = s.installBucket.WithPrefix(prefix)
	return s
}

func (s failingStore) DeletePrefix(ctx context.Context, prefix string) (deleted, locked int, err error) {
	if !strings.Contains(prefix, s.org) {
		return s.installBucket.DeletePrefix(ctx, prefix)
	}
	if s.over != nil {
		s.over()
		<-ctx.Done()
		return 0, 0, ctx.Err()
	}
	return 0, 0, errors.New("broken")
}
