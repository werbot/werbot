package orglife

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river/rivertest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// finishing ends a, which skipped skipped recordings, on the storage of the
// installation in the background.
func (r *replaceRig) finishing(t *testing.T, a ExportArgs, skipped int) <-chan error {
	t.Helper()
	keyID := one[string](t, r.rig, "SELECT max(enc_key) FROM org_export WHERE org_id = $1 AND enc_key <> 'org:lost'", a.Org)
	ended := make(chan error, 1)
	go func() {
		ended <- r.worker.finish(rivertest.WorkContext(t.Context(), r.river), a, &exportTarget{kind: "fs", keyID: keyID}, 1, skipped)
	}()
	return ended
}

// locking returns a transaction that holds the rows of exports until it ends.
func (r *replaceRig) locking(t *testing.T, exports ...ExportArgs) pgx.Tx {
	t.Helper()
	tx, err := r.sys.Begin(t.Context())
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback(context.WithoutCancel(t.Context())) })
	for _, a := range exports {
		_, err = tx.Exec(t.Context(), "SELECT FROM org_export WHERE id = $1 FOR UPDATE", a.ExportID)
		require.NoError(t, err)
	}
	return tx
}

// TestExportReadyInOrderOfUserDeletion: the deletion of a user reaches the exports of
// the user one after the other. The end of an export that comes in between waits, and
// holds none that the deletion still has to reach, wherever the rows lie.
func TestExportReadyInOrderOfUserDeletion(t *testing.T) {
	t.Parallel()
	for name, newFirst := range map[string]bool{"the older one lies first": false, "the new one lies first": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReplaceRig(t)
			user := dbtest.User(t, r.pool, r.a.ID, "member")
			old, a, between := r.next(t, 0), r.pending(t, r.a), r.pending(t, r.b)
			first, last := old, a
			if newFirst {
				first, last = a, old
			}
			rows := []uuid.UUID{first.ExportID, between.ExportID, last.ExportID}
			for _, id := range rows { // a changed row goes to the end of the table
				r.exec(t, "UPDATE org_export SET requested_by = $2 WHERE id = $1", id, user)
			}
			require.Equal(t, rows, one[[]uuid.UUID](t, r.rig, "SELECT array_agg(id ORDER BY ctid) FROM org_export WHERE requested_by = $1", user))

			tx := r.locking(t, between)
			deleted := make(chan error, 1)
			go func() {
				deleted <- r.system(t, func(tx pgx.Tx) error {
					_, err := tx.Exec(t.Context(), "DELETE FROM users WHERE id = $1", user)
					return err
				})
			}()
			r.waitLock(t, 1)
			ended := r.finishing(t, a, 0)
			r.waitLock(t, 2)
			_, err := tx.Exec(t.Context(), "SELECT FROM org_export WHERE id = $1 FOR UPDATE NOWAIT", last.ExportID)
			require.NoError(t, err, "the deletion still has to reach it")
			require.NoError(t, tx.Commit(t.Context()))

			require.NoError(t, errors.Join(<-deleted, <-ended))
			assert.Equal(t, []uuid.UUID{a.ExportID}, r.ready(t))
			assert.Equal(t, a.ExportID.String(), r.replacedBy(t, old))
			assert.Equal(t, `system org_export.ready org_export {"complete": true, "skipped_recordings": 0}`, r.audited(t, a), "once")
			assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM org_export WHERE requested_by = $1", user))
		})
	}
}

// TestExportReadyWaitsForReplacedOnly: the end of an export does not wait for a row of
// one that it leaves as it is.
func TestExportReadyWaitsForReplacedOnly(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	over, lost := r.made(t, r.a, "fs", "ready", "-1 second"), r.made(t, r.a, "fs", "ready", "1 hour")
	r.exec(t, "UPDATE org_export SET enc_key = 'org:lost' WHERE id = $1", lost.ExportID)
	best, old, a := r.made(t, r.a, "fs", "ready", "1 hour"), r.made(t, r.a, "fs", "ready", "2 hours"), r.pending(t, r.a)
	failed := r.made(t, r.a, "fs", "failed", "1 hour")
	r.exec(t, "UPDATE org_export SET skipped_recordings = 5 WHERE id = $1", old.ExportID)
	r.locking(t, over, lost, best, failed, ExportArgs{Org: r.b.ID, ExportID: r.b.Export})

	require.NoError(t, <-r.finishing(t, a, 7))
	assert.Equal(t, a.ExportID.String(), r.replacedBy(t, old))
	assert.ElementsMatch(t, []uuid.UUID{lost.ExportID, best.ExportID, a.ExportID}, r.ready(t))
}

// TestExportBucketGoesWhileItWaits: an export is not ready in an own bucket that was
// removed while its end waited for the row of an older one.
func TestExportBucketGoesWhileItWaits(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	old := r.next(t, 0)
	r.own(t)
	a := r.pending(t, r.a)
	tx := r.locking(t, old)
	ended := make(chan error, 1)
	go func() { ended <- r.work(t.Context(), r.worker, a, jobs.QueueOrgExportOwn, 1) }()
	r.waitLock(t, 1)
	_, err := r.storage.Delete(owner(t, r.a))
	require.NoError(t, err)
	require.NoError(t, tx.Commit(t.Context()))
	require.ErrorIs(t, <-ended, errBucketWent)
	assert.Equal(t, []uuid.UUID{old.ExportID}, r.ready(t))
	assert.Zero(t, r.fake.Count(exportPrefix(a)))
}

// TestExportReadyAfterDeadlock: when the database ends the transaction that makes an
// export ready for the sake of another one, the export is ready all the same, once.
func TestExportReadyAfterDeadlock(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	old, a := r.next(t, 0), r.pending(t, r.a)
	r.ddl(t, `CREATE SEQUENCE ends; GRANT USAGE ON SEQUENCE ends TO werbot_app;
		CREATE FUNCTION end_first() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
			IF nextval('ends') = 1 THEN RAISE EXCEPTION USING ERRCODE = 'deadlock_detected'; END IF;
			RETURN NEW;
		END $$;
		CREATE TRIGGER end_first BEFORE UPDATE ON org_export FOR EACH ROW WHEN (NEW.status = 'expired') EXECUTE FUNCTION end_first()`)
	require.NoError(t, <-r.finishing(t, a, 0))
	assert.Equal(t, 2, one[int](t, r.rig, "SELECT last_value::int FROM ends"), "control: the first one was ended")
	assert.Equal(t, []uuid.UUID{a.ExportID}, r.ready(t))
	assert.Equal(t, a.ExportID.String(), r.replacedBy(t, old))
	assert.Equal(t, `system org_export.ready org_export {"complete": true, "skipped_recordings": 0}`, r.audited(t, a), "once")
}
