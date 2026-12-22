package orglife

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"

	"github.com/werbot/werbot/internal/platform/jobs"
)

// PurgeOwnArgs is the orglife.purge_own job, which deletes the objects of old
// exports of one organization from its own bucket. orglife.purge queues it.
type PurgeOwnArgs struct {
	Org uuid.UUID `json:"org_id"`
}

// Kind implements river.JobArgs.
func (PurgeOwnArgs) Kind() string { return "orglife.purge_own" }

// InsertOpts keeps one live job per organization in the queue of the own buckets,
// where a slow one holds up neither maintenance nor, with the second worker,
// another organization. It has one attempt: orglife.purge queues the next one.
func (PurgeOwnArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{Queue: jobs.QueueOrgExportOwn, MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByArgs: true, ByState: liveStates}}
}

type purgeOwnWorker struct {
	river.WorkerDefaults[PurgeOwnArgs]
	exports *oldExports
}

// Timeout implements river.Worker.
func (*purgeOwnWorker) Timeout(*river.Job[PurgeOwnArgs]) time.Duration { return purgeTimeout }

// Work deletes what is due now, not what was due when the job was queued.
func (w *purgeOwnWorker) Work(ctx context.Context, job *river.Job[PurgeOwnArgs]) error {
	_, own, err := w.exports.withObject(ctx, job.Args.Org)
	if err != nil {
		return err
	}
	return w.exports.deleteObjects(ctx, own)
}
