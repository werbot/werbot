package session

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/session/dbq"
)

// dueRecordings are the recordings of @org_id due for deletion at @now, after
// the (ended_at, session_id) cursor: retain_until passed, or no retain_until and
// the later of the end of the session and the finish of the recording is before the cutoff
// @before (NULL: none is due by age). None is due while its session goes on, or may do so
// on a gateway that is away (lost_at). Those with a stale mark are among them, due or not.
// @left_out are the stores and data keys whose recordings the pass leaves as they
// are. A recording whose recording.lock job is not finished is not due yet: its
// lock rules were not asked (Ruling T7b-b). An organization that is blocked or to be
// deleted has none due, also when that change commits during a pass.
//
// It is not in queries, because sqlc does not know river_job. NOT IN is one
// lookup for the page; NOT EXISTS reads the jobs again for each recording and
// runs into the statement timeout at 10,000 of them. With a NULL among the
// jobs NOT IN would keep every recording of the organization, without a word.
const (
	isDue = `(s.ended_at IS NOT NULL AND (s.lost_at IS NULL OR s.gateway_instance_id IS NULL)
       AND coalesce(r.retain_until <= @now, greatest(s.ended_at, r.verified_at) < @before, false))`
	isStale       = `coalesce(r.deleting_at < now() - make_interval(secs => @stale), false)`
	endedAt       = `coalesce(s.ended_at, '9999-12-31')`
	dueRecordings = `
FROM recording r
JOIN session s ON s.id = r.session_id AND s.org_id = r.org_id
WHERE r.org_id = @org_id
  AND EXISTS (SELECT 1 FROM organization o WHERE o.id = @org_id AND o.state IN ('active', 'suspended'))
  AND (` + isDue + ` OR ` + isStale + `)
  AND r.store <> ALL(@left_out::text[]) AND (r.enc_key IS NULL OR r.enc_key <> ALL(@left_out::text[]))
  AND r.session_id NOT IN (SELECT (j.args->>'session_id')::uuid FROM river_job j
                           WHERE j.kind = 'recording.lock' AND j.finalized_at IS NULL AND j.args->>'org_id' = @org_id::text
                             AND j.args->>'session_id' IS NOT NULL)
  AND (` + endedAt + `, r.session_id) > (@after_ended::timestamptz, @after_session::uuid)`
)

// dueRecording is a row of duePage. Its EndedAt is the end of the recording for a
// hold: not before it was finished, and far ahead until then, for a gateway can send
// data long after the server ended its session. The cursor goes by the end of the session,
// SessionEnded, which is far ahead for one that goes on.
//
// Not Due is one that an earlier pass marked before it was cut off, and that has to stay
// now, for example because its session is open again. Stale is such a mark.
type dueRecording struct {
	dbq.FindRecordingsRow
	SessionEnded time.Time
	Due, Stale   bool
}

// duePage is one page of dueRecordings, with the columns of dueRecording.
const duePage = `
SELECT r.session_id, r.org_id, s.user_id, s.resource_id, s.started_at,
       CASE WHEN r.manifest_signature IS NULL THEN '9999-12-31' ELSE greatest(s.ended_at, r.verified_at) END,
       r.chunks, r.chunk_versions, r.manifest_version, r.store, r.enc_version, r.enc_key,
       coalesce((SELECT jsonb_object_agg(l.key, l.value) FROM resource_label l
                 WHERE l.resource_id = s.resource_id AND l.org_id = r.org_id), '{}'), ` + endedAt + `, ` + isDue + `, ` + isStale + dueRecordings + `
ORDER BY ` + endedAt + `, r.session_id
LIMIT @lim`

// dueCount counts the dueRecordings of the stores and data keys @parts.
const dueCount = `SELECT count(*)` + dueRecordings + ` AND (r.store = ANY(@parts::text[]) OR r.enc_key = ANY(@parts::text[]))`

// due reads the next page of o: the recordings due by its setting, by planned,
// the term of its plan (0: none), or by a rule. before is the cutoff of the
// first two, nil when the organization keeps recordings for ever. What the page
// before left out is counted in the metric.
func (p *retentionPass) due(ctx context.Context, o *orgRecordings, planned time.Duration) (rows []dueRecording, before *time.Time, err error) {
	err = dbx.System(ctx, p.pool, dbx.ReasonRetention, func(tx pgx.Tx) error {
		cutoff, err := dbq.New(tx).RecordingRetentionCutoff(ctx, dbq.RecordingRetentionCutoffParams{Now: p.now, OrgID: o.id, KeepSecs: planned.Seconds()})
		if err != nil {
			return err
		}
		if len(cutoff) > 0 {
			before = &cutoff[0]
		}
		args := pgx.NamedArgs{"org_id": o.id, "now": p.now, "before": before, "after_ended": o.afterEnded, "after_session": o.afterSession,
			"left_out": o.leftOut[:o.counted], "parts": o.leftOut[o.counted:], "lim": expiredPage, "stale": markStale.Seconds()}
		if len(o.leftOut) > o.counted {
			var n uint64
			if err := tx.QueryRow(ctx, dueCount, args).Scan(&n); err != nil {
				return err
			}
			p.skipped("left_out", n)
			o.counted = len(o.leftOut)
		}
		args["left_out"] = o.leftOut
		found, err := tx.Query(ctx, duePage, args)
		if err != nil {
			return err
		}
		rows, err = pgx.CollectRows(found, pgx.RowToStructByPos[dueRecording])
		return err
	})
	return rows, before, err
}
