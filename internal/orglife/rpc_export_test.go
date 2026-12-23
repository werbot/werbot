package orglife

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/principal"
)

// ddl changes the tables of the database.
func (r *jobRig) ddl(t *testing.T, sql string) {
	t.Helper()
	_, err := dbtest.OwnerPool(t, r.pool).Exec(t.Context(), sql)
	require.NoError(t, err, sql)
}

// handler is an ExportHandler of the server of r. Its River client does not run,
// so a job stays available.
func (r *jobRig) handler(t *testing.T) *ExportHandler {
	t.Helper()
	workers := river.NewWorkers()
	river.AddWorker(workers, r.worker)
	c, err := jobs.NewClient(r.pool, workers, nil, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	return NewExportHandler(r.pool, r.stores, c)
}

// newStartRig is a jobRig whose A has only the two days old export of its tenant.
func newStartRig(t *testing.T) (*jobRig, *ExportHandler) {
	t.Helper()
	r := newJobRig(t)
	r.exec(t, "DELETE FROM org_export WHERE org_id = $1 AND id = $2", r.a.ID, r.ofA.ExportID)
	return r, r.handler(t)
}

func start(ctx context.Context, h *ExportHandler) (*werbotv1.OrgExport, error) {
	res, err := h.StartExport(ctx, connect.NewRequest(&werbotv1.StartExportRequest{}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetExport(), nil
}

// started counts the exports, their jobs and their org_export.start events of A.
func (r *jobRig) started(t *testing.T) string {
	t.Helper()
	return one[string](t, r.rig, `SELECT concat_ws(' ', (SELECT count(*) FROM org_export WHERE org_id = $1 AND id <> $2),
		(SELECT count(*) FROM river_job WHERE args->>'org_id' = $1::uuid::text), (SELECT count(*) FROM audit_event WHERE org_id = $1 AND action = 'org_export.start'))`, r.a.ID, r.a.Export)
}

// TestStartExport: the owner gets one export in 24 hours, with its job and its
// audit event; one that failed or is older does not count, nor does one of B.
func TestStartExport(t *testing.T) {
	r, h := newStartRig(t)
	x, err := start(owner(t, r.a), h)
	require.NoError(t, err, "the export of the tenant is two days old and B has a new one")
	assert.Equal(t, []string{"pending", r.a.Owner.String(), "", ""}, []string{x.GetStatus(), x.GetRequestedBy(), x.GetDownloadUrl(), x.GetFailureCode()})
	assert.WithinDuration(t, time.Now(), x.GetCreatedAt().AsTime(), time.Minute)
	assert.Nil(t, x.GetExpiresAt())
	args := ExportArgs{Org: r.a.ID, ExportID: uuid.MustParse(x.GetId())}
	assert.Equal(t, "org_export available 0/5", r.jobs(t, args))
	assert.Equal(t, `user org_export.start org_export {"organization_state": "active"}`, r.audited(t, args))
	assert.Equal(t, r.a.Owner, one[uuid.UUID](t, r.rig, "SELECT actor_user_id FROM audit_event WHERE action = 'org_export.start'"))

	created := x.GetCreatedAt().AsTime()
	for _, status := range []string{"ready", "expired"} {
		r.exec(t, `UPDATE org_export SET status = $2, store = 'fs', enc_key = 'x', object_key = 'x', expires_at = now() WHERE id = $1`, args.ExportID, status)
		_, err = start(owner(t, r.a), h)
		assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err), status)
		text, _ := strings.CutPrefix(err.Error(), "resource_exhausted: next export possible at ")
		text, ok := strings.CutSuffix(text, ": too many requests")
		require.True(t, ok, err)
		next, err := time.Parse("2006-01-02T15:04:05Z", text)
		require.NoError(t, err)
		assert.False(t, next.Before(created.Add(24*time.Hour)), "not a moment too early")
		assert.WithinDuration(t, created.Add(24*time.Hour), next, time.Second)
	}
	assert.Equal(t, "1 1 1", r.started(t))

	r.exec(t, "UPDATE org_export SET status = 'failed', failure_code = 'timeout' WHERE id = $1", args.ExportID)
	_, err = start(owner(t, r.a), h)
	require.NoError(t, err, "a failed one does not count")
	r.exec(t, "UPDATE org_export SET status = 'expired', store = 'fs', enc_key = 'x', object_key = 'x', expires_at = now() WHERE org_id = $1 AND status = 'pending'", r.a.ID)
	r.exec(t, "UPDATE org_export SET created_at = created_at - interval '24 hours' WHERE org_id = $1", r.a.ID)
	_, err = start(owner(t, r.a), h)
	require.NoError(t, err, "24 hours later")
	assert.Equal(t, "3 3 3", r.started(t))
	r.requireBUntouched(t)
}

// TestStartExportRoles: only an owner exports.
func TestStartExportRoles(t *testing.T) {
	r, h := newStartRig(t)
	for _, role := range []string{principal.RoleAdmin, principal.RoleMember} {
		_, err := start(as(t, r.a, role), h)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), role)
	}
	_, err := start(t.Context(), h)
	assert.Equal(t, connect.CodeUnauthenticated, connect.CodeOf(err))
	assert.Equal(t, "0 0 0", r.started(t))
	_, err = start(owner(t, r.a), h)
	require.NoError(t, err, "control")
}

// TestStartExportParallel: of many starts at once one makes an export. All of them
// wait for the lock of the organization before the first may go on.
func TestStartExportParallel(t *testing.T) {
	r, h := newStartRig(t)
	const starts = 3 // and the holder: the least connections of a pool
	errs := make(chan error, starts)
	require.NoError(t, dbx.InOrg(t.Context(), r.pool, r.a.ID, uuid.Nil, func(tx pgx.Tx) error {
		login := dbtest.LoginPool(t, r.pool)
		_, err := tx.Exec(t.Context(), "SELECT FROM organization WHERE id = $1 FOR UPDATE", r.a.ID)
		require.NoError(t, err)
		for range starts {
			go func() { _, err := start(owner(t, r.a), h); errs <- err }()
		}
		require.Eventually(t, func() bool {
			var n int
			err := login.QueryRow(t.Context(), "SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n)
			return err == nil && n == starts
		}, 20*time.Second, 20*time.Millisecond)
		return nil
	}))
	var made int
	for range starts {
		if err := <-errs; err == nil {
			made++
		} else {
			assert.EqualError(t, err, notFinished)
		}
	}
	assert.Equal(t, 1, made)
	assert.Equal(t, "1 1 1", r.started(t))
	r.requireBUntouched(t)
}

// TestStartExportQueue: the settings of the own bucket decide the queue. When they
// cannot be read there is no export, and no other queue.
func TestStartExportQueue(t *testing.T) {
	r, h := newStartRig(t)
	r.own(t)
	r.ddl(t, "ALTER TABLE org_storage RENAME TO gone")
	_, err := start(owner(t, r.a), h)
	assert.Equal(t, connect.CodeInternal, connect.CodeOf(err))
	assert.Equal(t, "0 0 0", r.started(t))
	r.ddl(t, "ALTER TABLE gone RENAME TO org_storage")
	x, err := start(owner(t, r.a), h)
	require.NoError(t, err)
	assert.Equal(t, "org_export_own available 0/5", r.jobs(t, ExportArgs{r.a.ID, uuid.MustParse(x.GetId())}))
}

// failingJobs is a River client that inserts and then fails.
type failingJobs struct{ exportInserter }

func (f failingJobs) InsertTx(ctx context.Context, tx pgx.Tx, args river.JobArgs, opts *river.InsertOpts) (*rivertype.JobInsertResult, error) {
	res, err := f.exportInserter.InsertTx(ctx, tx, args, opts)
	if err == nil {
		err = errors.New("no more jobs")
	}
	return res, err
}

// TestStartExportIsOneTransaction: without its job or its audit event there is no
// export, so nothing counts against the next one.
func TestStartExportIsOneTransaction(t *testing.T) {
	r, h := newStartRig(t)
	good := h.jobs
	h.jobs = failingJobs{good}
	_, err := start(owner(t, r.a), h)
	require.Error(t, err)
	assert.Equal(t, "0 0 0", r.started(t))
	h.jobs = good
	r.ddl(t, "ALTER TABLE audit_event ADD CONSTRAINT refused CHECK (action <> 'org_export.start') NOT VALID")
	_, err = start(owner(t, r.a), h)
	require.Error(t, err)
	assert.Equal(t, "0 0 0", r.started(t))
	r.ddl(t, "ALTER TABLE audit_event DROP CONSTRAINT refused")
	_, err = start(owner(t, r.a), h)
	require.NoError(t, err, "control")
}

func get(ctx context.Context, h *ExportHandler, id uuid.UUID) (*werbotv1.OrgExport, error) {
	res, err := h.GetExport(ctx, connect.NewRequest(&werbotv1.GetExportRequest{Id: id.String()}))
	if err != nil {
		return nil, err
	}
	return res.Msg.GetExport(), nil
}

// TestGetExport: the owner sees the state of an export, with a link only while it
// can be downloaded and with the number of missing recordings. One of B does not
// exist.
func TestGetExport(t *testing.T) {
	r, h := newStartRig(t)
	id := r.a.Export
	x, err := get(owner(t, r.a), h, id)
	require.NoError(t, err)
	assert.Equal(t, []any{"ready", int64(1), "/api/exports/" + id.String(), int32(0), ""},
		[]any{x.GetStatus(), x.GetBytes(), x.GetDownloadUrl(), x.GetSkippedRecordings(), x.GetFailureCode()})
	assert.WithinDuration(t, time.Now().Add(5*24*time.Hour), x.GetExpiresAt().AsTime(), time.Minute)

	for sql, want := range map[string][]any{
		"skipped_recordings = 3":                      {"ready", "/api/exports/" + id.String(), int32(3), ""},
		"expires_at = now()":                          {"expired", "", int32(3), ""},
		"status = 'expired'":                          {"expired", "", int32(3), ""},
		"status = 'failed', failure_code = 'timeout'": {"failed", "", int32(3), "timeout"},
		"status = 'running', expires_at = NULL":       {"running", "", int32(3), ""},
		"requested_by = NULL, status = 'pending'":     {"pending", "", int32(3), ""},
	} {
		t.Run(sql, func(t *testing.T) {
			r.exec(t, `UPDATE org_export SET skipped_recordings = 3, status = 'ready', failure_code = NULL, expires_at = now() + interval '1 day', requested_by = $2
				WHERE id = $1`, id, r.a.Owner)
			r.exec(t, "UPDATE org_export SET "+sql+" WHERE id = $1", id)
			x, err := get(owner(t, r.a), h, id)
			require.NoError(t, err)
			assert.Equal(t, want, []any{x.GetStatus(), x.GetDownloadUrl(), x.GetSkippedRecordings(), x.GetFailureCode()})
			assert.Equal(t, strings.Contains(sql, "expires_at = NULL"), x.GetExpiresAt() == nil)
			assert.Equal(t, strings.Contains(sql, "requested_by"), x.GetRequestedBy() == "")
		})
	}
	for name, id := range map[string]uuid.UUID{"of B": r.b.Export, "unknown": uuid.New()} {
		_, err = get(owner(t, r.a), h, id)
		assert.EqualError(t, err, "not_found: not found", name)
	}
	for _, role := range []string{principal.RoleAdmin, principal.RoleMember} {
		_, err = get(as(t, r.a, role), h, id)
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), role)
	}
	for ctx, want := range map[context.Context]connect.Code{owner(t, r.a): connect.CodeInvalidArgument,
		as(t, r.a, principal.RoleAdmin): connect.CodePermissionDenied, t.Context(): connect.CodeUnauthenticated} {
		_, err = h.GetExport(ctx, connect.NewRequest(&werbotv1.GetExportRequest{Id: "x"}))
		assert.Equal(t, want, connect.CodeOf(err), "who asks comes before what is asked")
	}
	r.requireBUntouched(t)
}

// TestListExports: the owner sees the newest exports of the own organization
// first, and no more than 100.
func TestListExports(t *testing.T) {
	r, h := newStartRig(t)
	list := func(ctx context.Context) (ids []string, err error) {
		res, err := h.ListExports(ctx, connect.NewRequest(&werbotv1.ListExportsRequest{}))
		if err != nil {
			return nil, err
		}
		for _, x := range res.Msg.GetExports() {
			ids = append(ids, x.GetId())
		}
		return ids, nil
	}
	x, err := start(owner(t, r.a), h)
	require.NoError(t, err)
	ids, err := list(owner(t, r.a))
	require.NoError(t, err)
	assert.Equal(t, []string{x.GetId(), r.a.Export.String()}, ids)
	ids, err = list(owner(t, r.b))
	require.NoError(t, err)
	assert.Equal(t, []string{r.ofB.ExportID.String(), r.b.Export.String()}, ids)

	r.exec(t, "INSERT INTO org_export (org_id, created_at) SELECT $1, now() - make_interval(days => 3 + n) FROM generate_series(1, 120) n", r.a.ID)
	ids, err = list(owner(t, r.a))
	require.NoError(t, err)
	assert.Len(t, ids, 100)
	assert.Equal(t, x.GetId(), ids[0])
	for _, role := range []string{principal.RoleAdmin, principal.RoleMember} {
		_, err = list(as(t, r.a, role))
		assert.Equal(t, connect.CodePermissionDenied, connect.CodeOf(err), role)
	}
}
