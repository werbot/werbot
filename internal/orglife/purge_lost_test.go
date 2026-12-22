package orglife

import (
	"context"
	"testing"

	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
)

// TestPurgeFailsLostExports: an export that is not over fails when no job for it
// can run any more, in either queue, and the audit log says so once. With a job
// that can, whatever its state or queue, it is left alone.
func TestPurgeFailsLostExports(t *testing.T) {
	r := newPurgeRig(t)
	r.stateOfB = r.state(t, r.b)
	live := map[string]ExportArgs{}
	over := []ExportArgs{r.pending(t, r.a)} // without any job
	for _, queue := range []string{jobs.QueueOrgExport, jobs.QueueOrgExportOwn} {
		for _, state := range rivertype.JobStates() {
			a := r.pending(t, r.a)
			r.exec(t, "UPDATE org_export SET status = 'running' WHERE id = $1", a.ExportID)
			r.job(t, a, queue, string(state), "8 hours")
			switch state {
			case rivertype.JobStateCancelled, rivertype.JobStateCompleted, rivertype.JobStateDiscarded:
				over = append(over, a)
			default:
				live[queue+" "+string(state)] = a
			}
		}
	}
	require.Len(t, live, 10)
	moved := r.pending(t, r.a) // to the other queue
	r.job(t, moved, jobs.QueueOrgExport, "completed", "1 minute")
	r.job(t, moved, jobs.QueueOrgExportOwn, "available", "1 minute")
	live["moved"] = moved

	for range 2 {
		r.purge(t)
		for name, a := range live {
			assert.NotContains(t, r.row(t, a), "failed", name)
			assert.Empty(t, r.audited(t, a), name)
		}
		for _, a := range over {
			assert.Equal(t, "failed interrupted", r.row(t, a))
			assert.Equal(t, `system org_export.failed org_export {"code": "interrupted"}`, r.audited(t, a))
		}
		assert.Equal(t, r.stateOfB, r.state(t, r.b))
	}
}

// TestPurgeJobOfAnother: a job keeps only the export of its organization and its
// id.
func TestPurgeJobOfAnother(t *testing.T) {
	r := newPurgeRig(t)
	lost := r.pending(t, r.a)
	r.job(t, ExportArgs{Org: r.b.ID, ExportID: lost.ExportID}, jobs.QueueOrgExport, "running", "0")
	r.job(t, ExportArgs{Org: r.a.ID, ExportID: r.ofB.ExportID}, jobs.QueueOrgExport, "running", "0")
	r.exec(t, `INSERT INTO river_job (kind, state, args, max_attempts) VALUES ('another.kind', 'available', jsonb_build_object('org_id', $1::text, 'export_id', $2::text), 1)`,
		lost.Org.String(), lost.ExportID.String())
	r.purge(t)
	assert.Equal(t, "failed interrupted", r.row(t, lost))
	assert.Equal(t, "pending", r.row(t, r.ofA), "control")
}

// TestPurgeWhileAttemptRuns: a leader that does not know the job discards it while
// its attempt still runs. The export fails, the attempt notices at its end and
// leaves no object. If the storage does not let that one go, its place is still
// in the row, and a purge after the attempt must have ended deletes it.
func TestPurgeWhileAttemptRuns(t *testing.T) {
	r := newPurgeRig(t)
	kind := r.own(t)
	attempt := func(a ExportArgs) error {
		r.job(t, a, jobs.QueueOrgExportOwn, "running", "1 minute")
		r.record(t, r.a, kind, "x")
		r.during(func(context.Context) {
			r.exec(t, "UPDATE river_job SET state = 'discarded', finalized_at = now() WHERE args->>'export_id' = $1", a.ExportID.String())
			r.purge(t)
			assert.Equal(t, "failed interrupted object", r.row(t, a))
			r.purgeOwn(t, r.a) // too early: nothing is stored yet
			assert.Equal(t, "failed interrupted object", r.row(t, a))
		})
		return r.work(t.Context(), r.worker, a, jobs.QueueOrgExportOwn, 1)
	}
	first := r.pending(t, r.a)
	require.NoError(t, attempt(first))
	assert.Zero(t, r.fake.Count(""), "the attempt deleted its object")
	assert.Equal(t, "failed interrupted object", r.row(t, first))
	assert.Equal(t, `system org_export.failed org_export {"code": "interrupted"}`, r.audited(t, first))

	second := r.pending(t, r.a)
	r.fake.asked("delete", denied)
	require.Error(t, attempt(second))
	require.Equal(t, 1, r.fake.Count(exportPrefix(second)), "control: it left one")
	r.fake.Intercept = nil
	for _, ago := range []string{"1 minute", "6 hours 9 minutes"} {
		r.exec(t, "UPDATE river_job SET attempted_at = now() - $1::interval WHERE state = 'discarded'", ago)
		r.purgeOwn(t, r.a)
		assert.Equal(t, 1, r.fake.Count(exportPrefix(second)), "the attempt may still run: %s", ago)
		assert.Equal(t, "failed interrupted object", r.row(t, first), ago)
	}

	r.exec(t, "UPDATE river_job SET attempted_at = now() - interval '6 hours 11 minutes' WHERE state = 'discarded'")
	r.purge(t)
	assert.Equal(t, 1, r.ownJobs(t, r.a))
	r.purgeOwn(t, r.a)
	assert.Equal(t, "failed interrupted", r.row(t, first))
	assert.Equal(t, "failed interrupted", r.row(t, second))
	assert.Zero(t, r.fake.Count(""))
	assert.Empty(t, r.stored(t))
}
