package orglife

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/secretbox"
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

// TestEnqueueResealOnce: replicas and repeated looks queue one job for each
// organization with something left; resealed_key_id is written only when
// nothing is left, taken back when a server of v1.2.0 writes again, and a new
// installation key starts the work again, for the data keys.
func TestEnqueueResealOnce(t *testing.T) {
	r := newRig(t)
	k := r.keys(t, r.box)
	empty := dbtest.Org(t, r.pool)
	c := r.client(t, k, slog.New(slog.DiscardHandler))
	look := func(box *secretbox.Box) int {
		t.Helper()
		left, err := EnqueueReseal(t.Context(), r.pool, c, box.KeyID(), false)
		require.NoError(t, err)
		return left
	}
	done := func() { // the jobs end
		r.exec(t, "UPDATE river_job SET state = 'completed', finalized_at = now() WHERE kind = 'orglife.reseal'")
	}
	assert.Equal(t, 2, look(r.box))
	assert.Equal(t, 2, look(r.box))
	assert.ElementsMatch(t, []string{r.a.ID.String() + " available", r.b.ID.String() + " available"}, r.queued(t))
	assert.Empty(t, r.resealedKeyID(t))
	for _, org := range []uuid.UUID{r.a.ID, r.b.ID} {
		assert.Empty(t, r.resealedKeyID(t), "something is left")
		_, err := Reseal(t.Context(), r.pool, k, org)
		require.NoError(t, err)
	}
	done()
	assert.Zero(t, look(r.box))
	assert.Equal(t, r.box.KeyID(), r.resealedKeyID(t))
	assert.Len(t, r.queued(t), 2, "no new job")

	ct, id, err := r.box.Seal([]byte("late"))
	require.NoError(t, err)
	r.exec(t, "UPDATE workload_ca SET ciphertext = $1, key_id = $2 WHERE org_id = $3", ct, id, r.b.ID)
	assert.Equal(t, 1, look(r.box))
	assert.Empty(t, r.resealedKeyID(t))
	assert.Equal(t, r.b.ID.String()+" available", r.queued(t)[2])
	_, err = Reseal(t.Context(), r.pool, k, r.b.ID)
	require.NoError(t, err)
	done()
	assert.Zero(t, look(r.box))

	renewed := newBox(t, 2, 1)
	assert.Equal(t, 2, look(renewed), "the data keys")
	assert.Empty(t, r.resealedKeyID(t))
	assert.Zero(t, one[int](t, r, "SELECT count(*) FROM river_job WHERE kind = 'orglife.reseal' AND args->>'org_id' = $1", empty.String()))
}

// TestEnqueueResealUnclear: while a table is left out because its key ids are
// not clear, nobody says that everything has moved. The rest is moved.
func TestEnqueueResealUnclear(t *testing.T) {
	r := newRig(t)
	k := r.keys(t, r.box)
	c := r.client(t, k, slog.New(slog.DiscardHandler))
	owner := dbtest.OwnerPool(t, r.pool)
	_, err := owner.Exec(t.Context(), "CREATE TABLE extra (org_id uuid NOT NULL, x_ciphertext bytea); SELECT werbot_org_rls('extra')")
	require.NoError(t, err)
	for _, want := range []int{2, 0} {
		left, err := EnqueueReseal(t.Context(), r.pool, c, r.box.KeyID(), false)
		require.ErrorContains(t, err, "no key column for extra.x_ciphertext")
		assert.Equal(t, want, left)
		assert.Empty(t, r.resealedKeyID(t))
		assert.Len(t, r.queued(t), 2)
		for _, tn := range []dbtest.Tenant{r.a, r.b} {
			if want > 0 {
				_, err := Reseal(t.Context(), r.pool, k, tn.ID)
				require.ErrorContains(t, err, "extra.x_ciphertext")
			}
			r.requireMoved(t, k, tn)
		}
	}
	_, err = owner.Exec(t.Context(), "DROP TABLE extra")
	require.NoError(t, err)
	_, err = EnqueueReseal(t.Context(), r.pool, c, r.box.KeyID(), false)
	require.NoError(t, err)
	assert.Equal(t, r.box.KeyID(), r.resealedKeyID(t), "control")
}

// TestEnqueueResealAlone: while one server looks the others do not wait.
func TestEnqueueResealAlone(t *testing.T) {
	r := newRig(t)
	c := r.client(t, r.keys(t, r.box), slog.New(slog.DiscardHandler))
	require.NoError(t, r.system(t, func(tx pgx.Tx) error {
		if _, err := tx.Exec(t.Context(), "SELECT pg_advisory_xact_lock($1)", resealLock); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		_, err := EnqueueReseal(ctx, r.pool, c, r.box.KeyID(), true)
		require.ErrorIs(t, err, errElsewhere)
		return nil
	}))
	assert.Empty(t, r.queued(t))
	left, err := EnqueueReseal(t.Context(), r.pool, c, r.box.KeyID(), true)
	require.NoError(t, err)
	assert.Equal(t, 2, left)
}

// TestResealOrgKeyUnusable: an organization whose key is lost, damaged or
// wrapped with an unknown key gets no other one: nothing of it changes, it is
// reported and tried again a day later. The others are moved.
func TestResealOrgKeyUnusable(t *testing.T) {
	for name, c := range map[string]struct {
		sql  string
		want error
	}{
		"lost":    {"DELETE FROM org_key WHERE org_id = $1", orgkey.ErrNoKey},
		"damaged": {"UPDATE org_key SET wrapped = 'damaged' WHERE org_id = $1", nil},
		"unknown": {"UPDATE org_key SET wrap_key_id = 'ffffffff' WHERE org_id = $1", secretbox.ErrUnknownKey},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			ct, id, err := r.keys(t, r.box).Seal(t.Context(), r.a.ID, []byte("new"))
			require.NoError(t, err)
			r.exec(t, "UPDATE workload_ca SET ciphertext = $1, key_id = $2 WHERE org_id = $3", ct, id, r.a.ID)
			r.exec(t, c.sql, r.a.ID)
			before := r.dump(t, r.a.ID)

			k, log := r.keys(t, r.box), &bytes.Buffer{}
			_, err = Reseal(t.Context(), r.pool, k, r.a.ID)
			require.ErrorIs(t, err, errOrgKey)
			if c.want != nil {
				require.ErrorIs(t, err, c.want)
			}
			snooze, ok := errors.AsType[*river.JobSnoozeError](r.work(t, k, r.a.ID, 1, log))
			require.True(t, ok)
			assert.Equal(t, resealAgain, snooze.Duration)
			assert.Contains(t, log.String(), "secrets of an organization cannot be moved to its key")
			assert.Contains(t, log.String(), r.a.ID.String())
			assert.Equal(t, before, r.dump(t, r.a.ID))
			require.NoError(t, r.work(t, k, r.b.ID, 1, log))
			r.requireMoved(t, k, r.b)
		})
	}
}

// TestResealKeyLostWithRecordings: sealed recordings alone tell that the key of
// an organization was lost: no other one is made and its secrets stay as they
// are. A plain recording does not tell so.
func TestResealKeyLostWithRecordings(t *testing.T) {
	r := newRig(t)
	k := r.keys(t, r.box)
	require.Positive(t, one[int](t, r, "SELECT count(*) FROM recording WHERE org_id = $1", r.b.ID))
	require.Positive(t, r.exec(t, "UPDATE recording SET enc_version = 1, enc_key = 'org:00000000' WHERE org_id = $1", r.a.ID))
	before := r.dump(t, r.a.ID)
	_, err := Reseal(t.Context(), r.pool, k, r.a.ID)
	require.ErrorIs(t, err, errOrgKey)
	require.ErrorIs(t, err, orgkey.ErrNoKey)
	assert.Equal(t, before, r.dump(t, r.a.ID))
	assert.Zero(t, one[int](t, r, "SELECT count(*) FROM org_key WHERE org_id = $1", r.a.ID))
	_, err = Reseal(t.Context(), r.pool, k, r.b.ID)
	require.NoError(t, err)
	r.requireMoved(t, k, r.b)
}

// TestResealWorker: a failure that can pass is repeated, at most resealTries
// times in a row; a value that cannot be moved is reported by table, columns,
// organization and number, never with its bytes, and waits a day.
func TestResealWorker(t *testing.T) {
	r := newRig(t)
	k, log := r.keys(t, r.box), &bytes.Buffer{}
	assert.Less(t, (&resealWorker{}).Timeout(nil), jobs.RescueStuckJobsAfter)
	r.exec(t, "UPDATE audit_sink SET secret_ciphertext = 'unreadable value' WHERE org_id = $1", r.a.ID)

	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	defer func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) }()
	_, err = tx.Exec(t.Context(), "SELECT 1 FROM workload_ca WHERE org_id = $1 FOR UPDATE", r.a.ID)
	require.NoError(t, err)
	require.ErrorIs(t, r.work(t, k, r.a.ID, 1, log), errBusy)
	assert.NotContains(t, log.String(), "cannot be", "reported when the tries end")
	assert.Contains(t, log.String(), "secrets moved to the key of the organization")
	assert.Contains(t, log.String(), "count=9")
	snooze, ok := errors.AsType[*river.JobSnoozeError](r.work(t, k, r.a.ID, resealTries, log))
	require.True(t, ok)
	assert.Equal(t, resealAgain, snooze.Duration)
	assert.Contains(t, log.String(), "rows are in use")
	require.NoError(t, tx.Rollback(t.Context()))

	log.Reset()
	_, ok = errors.AsType[*river.JobSnoozeError](r.work(t, k, r.a.ID, 1, log))
	require.True(t, ok)
	assert.Contains(t, log.String(), "count=1")
	line := ""
	for l := range strings.Lines(log.String()) {
		if strings.Contains(l, "stored secrets cannot be opened and stay as they are") {
			line = l
		}
	}
	for _, want := range []string{"org_id=" + r.a.ID.String(), "table=audit_sink", "columns=[secret_ciphertext]", "count=1", "err="} {
		assert.Contains(t, line, want)
	}
	assert.NotContains(t, log.String(), "unreadable value")
	assert.NotContains(t, log.String(), "secret of ")

	r.exec(t, "UPDATE audit_sink SET secret_ciphertext = NULL, key_id = NULL WHERE org_id = $1", r.a.ID)
	require.NoError(t, r.work(t, k, r.a.ID, 1, log))
}

// TestResealJobs: started with River, a look moves everything; what cannot be
// moved waits a day, a look of the running server leaves it waiting and one at
// a start does not.
func TestResealJobs(t *testing.T) {
	r := newRig(t)
	stranger, id, err := newBox(t, 9).Seal([]byte("x"))
	require.NoError(t, err)
	r.exec(t, "UPDATE audit_sink SET secret_ciphertext = $1, key_id = $2 WHERE org_id = $3", stranger, id, r.a.ID)
	k := r.keys(t, r.box)
	c := r.client(t, k, slog.New(slog.DiscardHandler))
	require.NoError(t, c.Start(t.Context()))
	t.Cleanup(func() { _ = c.Stop(context.WithoutCancel(t.Context())) })
	look := func(now bool) int {
		t.Helper()
		left, err := EnqueueReseal(t.Context(), r.pool, c, r.box.KeyID(), now)
		require.NoError(t, err)
		return left
	}
	waits := func() bool {
		return assert.ObjectsAreEqual([]string{r.a.ID.String() + " scheduled", r.b.ID.String() + " completed"}, r.queuedSorted(t))
	}
	require.Equal(t, 2, look(false))
	require.Eventually(t, waits, 20*time.Second, 50*time.Millisecond)
	r.requireMoved(t, k, r.b)
	snoozes := func() int {
		return one[int](t, r, "SELECT coalesce((metadata->>'snoozes')::int, 0) FROM river_job WHERE kind = 'orglife.reseal' AND state = 'scheduled'")
	}
	require.Equal(t, 1, snoozes())
	require.Equal(t, 1, look(false))
	assert.True(t, waits())
	assert.Equal(t, 1, snoozes(), "the running server lets it wait")
	require.Equal(t, 1, look(true))
	require.Eventually(t, func() bool { return waits() && snoozes() == 2 }, 20*time.Second, 50*time.Millisecond, "a start does not")
}

func (r *rig) queuedSorted(t testing.TB) []string {
	out := r.queued(t)
	if len(out) == 2 && !strings.HasPrefix(out[0], r.a.ID.String()) {
		out[0], out[1] = out[1], out[0]
	}
	return out
}
