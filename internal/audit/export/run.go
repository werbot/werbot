package export

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk"
)

// EmailQueue enqueues an email in the caller's transaction (notify.Queue).
type EmailQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error
}

// Deps is what export runs and the schedule need.
type Deps struct {
	Pool    *pgxpool.Pool
	Keys    *orgkey.Keys      // open the sink secrets
	Formats map[string]Format // by audit_sink.format (audit.Formats)
	Emails  EmailQueue
	WebURL  string
	Metrics *metrics.Registry
	Logger  *slog.Logger
	// Kinds are the sink kinds; nil: the core kinds only.
	Kinds *Registry
	// License is what an organization may use; nil: nothing is granted.
	License GrantFunc
	// grants are those of the organization of a run (forOrg, OpenRow).
	grants map[sdk.Feature]sdk.Grant
}

func (d Deps) registry() *Registry { return cmp.Or(d.Kinds, coreKinds) }

// forOrg is d with the grants of org. It is called before the transaction of
// a batch opens, when the kind of the sink is not known yet: so a core sink
// waits for the source of plans too, at most 2 s when it hangs, on a worker of
// the export queue.
func (d Deps) forOrg(ctx context.Context, org uuid.UUID) Deps {
	d.grants = d.registry().Grants(ctx, org, d.License)
	return d
}

// runBudget is the time after which Run leaves the rest to the next one;
// the kind of the sink sets the batch limits.
const runBudget = time.Minute

// coreKinds serves Deps without Kinds.
var coreKinds = NewRegistry(CoreKinds()...)

// Fixed texts of a sink whose kind cannot deliver; the cursor stays.
var (
	ErrUnknownKind = errors.New("unknown sink kind")    // also the sink API's text (AuditSinkService)
	ErrNotLicensed = errors.New("feature not licensed") // also the sink API's text (AuditSinkService)
)

// errAhead is recorded, not returned: the schedule asks again after 5 s, so
// the sink goes on right after the restart (audit.KeepOrder).
var errAhead = errors.New("the database was replaced under the server: restart the server")

// kind is the registered kind name; a module kind needs its feature
// enforced for the organization of the sink (an expired license or a frozen
// plan keeps delivering).
func (d Deps) kind(name string) (sdk.AuditSinkKind, error) {
	k, ok := d.registry().Lookup(name)
	switch {
	case !ok:
		return k, ErrUnknownKind
	case k.Feature != "" && !d.grants[k.Feature].Enforce:
		return k, ErrNotLicensed
	}
	return k, nil
}

// step is what follows one batch.
type step int

const (
	stepStop step = iota // the sink is busy, gone, disabled or failed
	stepNext             // the stream is done
	stepMore             // the stream may hold more
)

// Run delivers the undelivered events of one sink, the audit stream first,
// then the queries stream, each batch in its own transaction, until both are
// done or runBudget is spent. A batch starts only while ctx leaves the kind's
// Timeout, so a job never passes its own timeout. A sink another Run is
// delivering is left to it (nil). An error keeps the cursor and chain where
// they were.
func Run(ctx context.Context, d Deps, orgID, sinkID uuid.UUID) error {
	deadline := time.Now().Add(runBudget)
	for _, s := range []Stream{StreamAudit, StreamQueries} {
		for {
			st, err := runOnce(ctx, d, orgID, sinkID, s)
			if err != nil || st == stepStop || (st == stepMore && !time.Now().Before(deadline)) {
				return err
			}
			if st == stepNext {
				break
			}
		}
	}
	return nil
}

// runOnce delivers one batch of stream s in one transaction: lock, read,
// deliver, then write the cursor, the chain and the sink state. The lock and
// the reads assign no xid, so a transaction waiting on a receiver never
// holds back the xmin bound of other sinks (Ruling G11).
func runOnce(ctx context.Context, d Deps, org, sinkID uuid.UUID, s Stream) (st step, err error) {
	var failed error
	var late int
	d = d.forOrg(ctx, org)
	err = dbx.InOrg(ctx, d.Pool, org, uuid.Nil, recovered(ctx, d, sinkID, func(tx pgx.Tx) error {
		row, ok, err := lockedSink(ctx, dbq.New(tx), org, sinkID)
		switch {
		case err != nil || !ok:
			return err
		case row.Ahead:
			if row.LastError != errAhead.Error() { // once, not every 5 s
				d.Logger.WarnContext(ctx, "audit export stopped: "+errAhead.Error(), "org_id", org, "sink", sinkID)
			}
			return sinkFailed(ctx, dbq.New(tx), org, row, errAhead)
		case s == StreamQueries && !readsQueries(row.Categories):
			st = stepNext
			return nil
		}
		st, late, failed, err = exportBatch(ctx, d, tx, org, row, s)
		return err
	}))
	if err != nil {
		recordFailure(ctx, d, org, sinkID, err)
		return stepStop, err
	}
	if late > 0 { // after COMMIT: a rolled-back batch counts nothing
		d.Metrics.Counter(LateMetric, "Audit events delivered after the sink time window.", "sink", sinkID.String()).Add(uint64(late))
	}
	return st, failed
}

// lockedSink takes the sink's lock and reads it; ok is false when another
// Run holds the lock or the sink is gone, disabled, of another org or of a blocked one.
func lockedSink(ctx context.Context, q *dbq.Queries, org, sinkID uuid.UUID) (dbq.GetSinkForExportRow, bool, error) {
	locked, err := q.TryLockSink(ctx, sinkID)
	if err != nil || !locked {
		return dbq.GetSinkForExportRow{}, false, err
	}
	row, err := q.GetSinkForExport(ctx, dbq.GetSinkForExportParams{ID: sinkID, OrgID: org})
	if errors.Is(err, pgx.ErrNoRows) {
		return row, false, nil
	}
	return row, err == nil && row.Enabled, err
}

// queryCategories are the sink categories the queries stream carries. Every
// sink reads the audit stream: it carries the sink's own export.gap
// (Ruling F-I1).
var queryCategories = []string{"queries", "tool_calls"}

// readsQueries reports whether a sink of categories reads the queries stream.
func readsQueries(categories []string) bool {
	return slices.ContainsFunc(queryCategories, func(c string) bool { return slices.Contains(categories, c) })
}

// exportBatch reads, delivers and records one batch. late counts the late
// records of a delivered batch. failed is the sink's error (kind, license,
// config, format or delivery), recorded on the sink; err is a database
// error, which rolls the transaction back.
func exportBatch(ctx context.Context, d Deps, tx pgx.Tx, org uuid.UUID, row dbq.GetSinkForExportRow, s Stream) (st step, late int, failed, err error) {
	q := dbq.New(tx)
	sink, failed := sinkOf(ctx, d, org, row)
	if failed != nil {
		return stepStop, 0, failed, sinkFailed(ctx, q, org, row, failed)
	}
	if dl, ok := ctx.Deadline(); ok && time.Until(dl) < sink.kind.Timeout {
		return stepStop, 0, nil, nil // no time for one delivery: the next run takes the batch
	}
	b, err := Read(ctx, tx, org, s, cursorOf(row, s), sink.kind.MaxBatch)
	if err != nil {
		return stepStop, 0, nil, err
	}
	out, failed := prepare(sink, row, b)
	if failed == nil {
		out.to = cutCursor(b, out.used)
		failed = out.deliver(ctx)
	}
	switch {
	case failed == nil:
		return out.next(b), out.late, nil, saveDelivered(ctx, q, org, row, s, out)
	case errors.Is(failed, ErrGone):
		return stepStop, 0, nil, disableGone(ctx, d, tx, org, row.ID)
	}
	return stepStop, 0, failed, sinkFailed(ctx, q, org, row, failed)
}

// sinkFailed records failed as the sink's last error.
func sinkFailed(ctx context.Context, q *dbq.Queries, org uuid.UUID, row dbq.GetSinkForExportRow, failed error) error {
	return q.SinkFailed(ctx, dbq.SinkFailedParams{LastError: failed.Error(), ID: row.ID, OrgID: org})
}

// cursorOf is the sink's position in stream s.
func cursorOf(row dbq.GetSinkForExportRow, s Stream) Cursor {
	if s == StreamQueries {
		return Cursor{XID: row.QueryCursorXid, ID: row.QueryCursorID}
	}
	return Cursor{XID: row.CursorXid, ID: row.CursorID}
}

// cutCursor is the position after the first used events of b: the end of
// b, or for a batch cut by size the last event before the cut.
func cutCursor(b Batch, used int) Cursor {
	if used == len(b.Events) {
		return Cursor{XID: b.NextXID, ID: b.NextID}
	}
	e := b.Events[used-1]
	return Cursor{XID: e.XID, ID: e.ID}
}

// saveDelivered moves the cursor of s and the chain past out. Only a batch
// of the sink's last stream clears the failing state: Run reaches that
// stream after every earlier one delivered, so a stream that keeps failing
// keeps its episode (and its alert) while another stream delivers.
func saveDelivered(ctx context.Context, q *dbq.Queries, org uuid.UUID, row dbq.GetSinkForExportRow, s Stream, out batchOut) error {
	var chainID *uuid.UUID
	if out.chain.PrevID != uuid.Nil {
		chainID = &out.chain.PrevID
	}
	err := q.SinkDelivered(ctx, dbq.SinkDeliveredParams{Stream: string(s), CursorXid: out.to.XID, CursorID: out.to.ID,
		ChainHash: out.chain.Prev, ChainEventID: chainID, ID: row.ID, OrgID: org})
	if err != nil || s != lastStream(row.Categories) {
		return err
	}
	return q.SinkHealthy(ctx, dbq.SinkHealthyParams{ID: row.ID, OrgID: org})
}

// lastStream is the last stream Run reads for a sink of categories.
func lastStream(categories []string) Stream {
	if readsQueries(categories) {
		return StreamQueries
	}
	return StreamAudit
}

// disableGone disables a sink whose receiver answered 410 and audits it; the
// cursor stays, so a re-enabled sink resumes where it stopped.
func disableGone(ctx context.Context, d Deps, tx pgx.Tx, org, id uuid.UUID) error {
	if err := dbq.New(tx).DisableGoneSink(ctx, dbq.DisableGoneSinkParams{ID: id, OrgID: org}); err != nil {
		return err
	}
	d.Logger.WarnContext(ctx, "audit sink disabled: the receiver answered 410", "sink", id)
	return auditlog.Write(ctx, tx, auditlog.Event{OrgID: &org, ActorKind: "system", Action: "audit_sink.disabled",
		TargetType: "audit_sink", TargetID: id.String(), Data: map[string]any{"status": 410}})
}
