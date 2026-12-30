package orglife

import (
	"context"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	werbotv1 "github.com/werbot/werbot/gen/werbot/v1"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/jobs"
)

// lostRig is a replaceRig whose A has two ready exports, the less complete one with
// the later end, and lost its data key.
type lostRig struct {
	*replaceRig
	h          *ExportHandler
	best, some ExportArgs
	lost       string // its row of org_key
}

func newLostRig(t *testing.T) *lostRig {
	t.Helper()
	r := &lostRig{replaceRig: newReplaceRig(t)}
	r.h = r.handler(t)
	r.best, r.some = r.next(t, 0), r.next(t, 2)
	r.exec(t, "UPDATE org_export SET expires_at = now() + interval '2 days' WHERE id = $1", r.best.ExportID)
	r.exec(t, "UPDATE org_export SET expires_at = now() + interval '5 days' WHERE id = $1", r.some.ExportID)
	r.lost = one[string](t, r.rig, "SELECT to_jsonb(k)::text FROM org_key k WHERE org_id = $1", r.a.ID)
	r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
	r.worker.keys.Forget(r.a.ID)
	return r
}

// refused makes one more export of A, which fails at once.
func (r *lostRig) refused(t *testing.T) ExportArgs {
	t.Helper()
	a := r.pending(t, r.a)
	require.ErrorAs(t, r.work(t.Context(), r.worker, a, r.queue, 1), new(*rivertype.JobCancelError))
	require.Equal(t, "failed key_lost", r.row(t, a))
	return a
}

// until is refused_until of the export a as the owner gets it, in the list too; the
// zero time without one. No other export has one.
func (r *lostRig) until(t *testing.T, a ExportArgs) time.Time {
	t.Helper()
	x, err := get(owner(t, r.a), r.h, a.ExportID)
	require.NoError(t, err)
	list, err := r.h.ListExports(owner(t, r.a), connect.NewRequest(&werbotv1.ListExportsRequest{}))
	require.NoError(t, err)
	for _, l := range list.Msg.GetExports() {
		if l.GetId() == x.GetId() {
			assert.Equal(t, x.GetRefusedUntil().AsTime(), l.GetRefusedUntil().AsTime())
		} else {
			assert.Nil(t, l.GetRefusedUntil(), l.GetStatus())
		}
	}
	if x.GetRefusedUntil() == nil {
		return time.Time{}
	}
	return x.GetRefusedUntil().AsTime()
}

// TestExportRefusedUntil: while nothing but ready exports needs the lost key, the
// owner, the audit log and the log of the server say until when an export is refused:
// the end of the last of them, never earlier. An export that is over does not count,
// nor does one of B. One that failed for another reason has no date. After that date
// the next export works.
func TestExportRefusedUntil(t *testing.T) {
	t.Parallel()
	r := newLostRig(t)
	r.exec(t, `INSERT INTO org_export (org_id, status, store, enc_key, expires_at) VALUES ($1, 'expired', 'fs', 'org:00000000', now() + interval '6 days')`, r.a.ID)
	r.exec(t, "INSERT INTO org_export (org_id, status, failure_code) VALUES ($1, 'failed', 'AccessDenied')", r.a.ID)
	r.exec(t, "UPDATE org_export SET expires_at = now() + interval '9 days' WHERE id = $1", r.b.Export)
	r.stateOfB = r.state(t, r.b)
	end := one[time.Time](t, r.rig, "SELECT expires_at FROM org_export WHERE id = $1", r.some.ExportID)

	a := r.refused(t)
	until := r.until(t, a)
	assert.True(t, until.After(end) && until.Sub(end) <= time.Second, "%s is not the second after %s", until, end)
	date := until.Format(time.RFC3339)
	assert.Equal(t, `system org_export.failed org_export {"code": "key_lost", "refused_until": "`+date+`"}`, r.audited(t, a))
	assert.Contains(t, r.log.String(), `msg="organization export failed" org_id=`+r.a.ID.String()+" export_id="+a.ExportID.String()+" code=key_lost refused_until="+date)
	assert.NotContains(t, r.log.String(), orgkey.KeyIDPrefix, "no key id")

	r.exec(t, "UPDATE org_export SET expires_at = now() WHERE org_id = $1 AND status = 'ready'", r.a.ID)
	assert.Zero(t, r.until(t, a))
	r.open(t, r.next(t, 0))
	r.requireBUntouched(t)
}

// TestExportRefusedAtOnce: an export that ready ones refuse ends at its first attempt,
// so that the owner can act: River tries it no more, it leaves nothing, the audit log
// and the log of the server have it once, and the owner can start the next one, which
// works with the key that came back.
func TestExportRefusedAtOnce(t *testing.T) {
	t.Parallel()
	r := newLostRig(t)
	r.exec(t, "UPDATE org_export SET created_at = now() - interval '25 hours' WHERE org_id = $1", r.a.ID)
	r.damage(0)
	r.exec(t, "DELETE FROM river_job") // B has an export that waits
	objects := r.stored(t)
	r.server(t)
	begin := func() ExportArgs {
		x, err := start(owner(t, r.a), r.h)
		require.NoError(t, err)
		return ExportArgs{Org: r.a.ID, ExportID: uuid.MustParse(x.GetId())}
	}

	a := begin()
	r.waitJobs(t, a, "org_export cancelled 1/5")
	assert.Equal(t, "failed - - key_lost 0 -", r.columns(t, a))
	assert.Equal(t, 1, strings.Count(r.audited(t, a), "org_export.failed"))
	assert.Equal(t, 1, r.logged("organization export failed"))
	assert.Zero(t, r.logged("attempt failed"))
	assert.Equal(t, objects, r.stored(t))
	r.requireBUntouched(t) // and no file is left in the directory of the server

	r.exec(t, "INSERT INTO org_key SELECT * FROM jsonb_populate_record(NULL::org_key, $1::jsonb)", r.lost)
	next := begin()
	r.waitJobs(t, next, "org_export completed 1/5")
	r.open(t, next)
	r.requireBUntouched(t)
}

// TestExportRefusedWhileItRuns: the same when the key goes while the export runs: the
// archive that nobody could open is deleted. When it cannot be read what else needs
// the key, the export is tried again.
func TestExportRefusedWhileItRuns(t *testing.T) {
	t.Parallel()
	for name, unclear := range map[string]bool{"certain": false, "unclear": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newReplaceRig(t)
			old := r.next(t, 0)
			a := r.pending(t, r.a)
			r.during(func(context.Context) {
				r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
				r.worker.keys.Forget(r.a.ID)
				if unclear {
					r.ddl(t, "CREATE TABLE extra (org_id uuid NOT NULL, x_ciphertext bytea); SELECT werbot_org_rls('extra')")
				}
			})
			err := r.work(t.Context(), r.worker, a, r.queue, 1)
			require.ErrorIs(t, err, orgkey.ErrNoKey)
			assert.Equal(t, []string{"orgs/" + place(old)}, r.stored(t))
			r.requireBUntouched(t)
			if unclear {
				require.NotErrorAs(t, err, new(*rivertype.JobCancelError))
				assert.Equal(t, "running object", r.row(t, a))
				return
			}
			require.ErrorAs(t, err, new(*rivertype.JobCancelError))
			assert.Equal(t, "failed - - key_lost 0 -", r.columns(t, a))
		})
	}
}

// TestExportRefusedWithoutDate: when something else needs the lost key too, or the
// key is there and cannot be read, no date is known and none is said. Such an export
// is tried again.
func TestExportRefusedWithoutDate(t *testing.T) {
	t.Parallel()
	for name, sql := range map[string]string{
		"recording": "UPDATE recording SET enc_version = 1, enc_key = 'org:00000000' WHERE org_id = $1 AND final_hash IS NOT NULL",
		"secret": `INSERT INTO credential (org_id, resource_id, kind, slot, username, ciphertext, key_id)
			SELECT org_id, id, 'password', 'admin', 'root', 'x', 'org:00000000' FROM resource WHERE org_id = $1 LIMIT 1`,
		"key of the installation is missing": "INSERT INTO org_key (org_id, wrapped, wrap_key_id) VALUES ($1, 'x', '00000000')",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newLostRig(t)
			first := r.refused(t)
			require.NotZero(t, r.until(t, first), "control")
			require.Positive(t, r.exec(t, sql, r.a.ID))
			a := r.pending(t, r.a)
			for attempt := 1; attempt < 5; attempt++ {
				require.NotErrorAs(t, r.work(t.Context(), r.worker, a, r.queue, attempt), new(*rivertype.JobCancelError), "tried again")
				require.Equal(t, "pending", r.row(t, a))
			}
			require.ErrorAs(t, r.work(t.Context(), r.worker, a, r.queue, 5), new(*rivertype.JobCancelError))
			for _, x := range []ExportArgs{first, a} {
				got, err := get(owner(t, r.a), r.h, x.ExportID)
				require.NoError(t, err)
				assert.Nil(t, got.GetRefusedUntil())
			}
			assert.Equal(t, `system org_export.failed org_export {"code": "key_lost"}`, r.audited(t, a))
			assert.Contains(t, r.log.String(), a.ExportID.String()+" code=key_lost err=")
			r.requireBUntouched(t)
		})
	}
}

// TestExportWorksWithKeyOfAnotherAction: only an export is refused. When the owner
// sets an own bucket the organization gets a new key for its secret: the next export
// works with that, no date is said any more, and the older exports lie as they are
// until their own time is over.
func TestExportWorksWithKeyOfAnotherAction(t *testing.T) {
	t.Parallel()
	r := newLostRig(t)
	old := []keptExport{{r.best, r.whole(t, r.best)}, {r.some, r.whole(t, r.some)}}
	a := r.refused(t)
	require.NotZero(t, r.until(t, a), "control")

	r.own(t)
	r.queue = jobs.QueueOrgExportOwn
	assert.Zero(t, r.until(t, a))
	last := r.next(t, 0)
	r.open(t, last)
	r.purgeAll(t)
	r.requireWhole(t, old)
	assert.Equal(t, ids([]ExportArgs{r.best, r.some, last}), r.ready(t))

	r.exec(t, "UPDATE org_export SET expires_at = now() WHERE org_id = $1 AND id = ANY($2)", r.a.ID, []uuid.UUID{r.best.ExportID, r.some.ExportID})
	r.purgeAll(t)
	assert.Equal(t, []string{"expired", "expired", "ready object"}, []string{r.row(t, r.best), r.row(t, r.some), r.row(t, last)})
	assert.Empty(t, r.stored(t))
	r.requireBUntouched(t)
}
