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
	"github.com/werbot/werbot/internal/platform/auditlog"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/internal/platform/secretbox"
)

// EmailQueue enqueues an email in the caller's transaction (notify.Queue).
type EmailQueue interface {
	EnqueueTx(ctx context.Context, tx pgx.Tx, to, template string, data map[string]string) error
}

// Deps is what export runs and the schedule need.
type Deps struct {
	Pool    *pgxpool.Pool
	Box     *secretbox.Box
	Formats map[string]Format // by audit_sink.format (audit.Formats)
	Emails  EmailQueue
	WebURL  string
	Metrics *metrics.Registry
	Logger  *slog.Logger

	BatchSize     int           // events per read; 0 → 500
	MaxBatchBytes int           // bodies per delivery; 0 → 1 MiB
	RunBudget     time.Duration // one Run; 0 → 60 s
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
// done or RunBudget is spent. A sink another Run is delivering is left to it
// (nil). An error keeps the cursor and chain where they were.
func Run(ctx context.Context, d Deps, orgID, sinkID uuid.UUID) error {
	d.BatchSize = cmp.Or(d.BatchSize, 500)
	d.MaxBatchBytes = cmp.Or(d.MaxBatchBytes, 1<<20)
	deadline := time.Now().Add(cmp.Or(d.RunBudget, time.Minute))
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
	err = dbx.InOrg(ctx, d.Pool, org, uuid.Nil, recovered(ctx, d, sinkID, func(tx pgx.Tx) error {
		row, ok, err := lockedSink(ctx, dbq.New(tx), org, sinkID)
		switch {
		case err != nil || !ok:
			return err
		case !subscribed(row.Categories, s):
			st = stepNext
			return nil
		}
		st, failed, err = exportBatch(ctx, d, tx, org, row, s)
		return err
	}))
	if err != nil {
		recordFailure(ctx, d, org, sinkID, err)
		return stepStop, err
	}
	return st, failed
}

// lockedSink takes the sink's lock and reads it; ok is false when another
// Run holds the lock or the sink is gone, disabled or of another org.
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

// streamCategories are the sink categories each stream carries.
var streamCategories = map[Stream][]string{StreamAudit: {"audit", "sessions"}, StreamQueries: {"queries", "tool_calls"}}

// subscribed reports whether a sink of categories reads stream s.
func subscribed(categories []string, s Stream) bool {
	for _, c := range streamCategories[s] {
		if slices.Contains(categories, c) {
			return true
		}
	}
	return false
}

// exportBatch reads, delivers and records one batch. failed is the sink's
// error (config, format or delivery), recorded on the sink; err is a
// database error, which rolls the transaction back.
func exportBatch(ctx context.Context, d Deps, tx pgx.Tx, org uuid.UUID, row dbq.GetSinkForExportRow, s Stream) (st step, failed, err error) {
	q := dbq.New(tx)
	b, err := Read(ctx, tx, org, s, cursorOf(row, s), d.BatchSize)
	if err != nil {
		return stepStop, nil, err
	}
	out, failed := prepare(d, row, b)
	if failed == nil {
		if out.to, err = cutCursor(ctx, q, org, s, b, out.used); err != nil {
			return stepStop, nil, err
		}
		failed = out.deliver(ctx)
	}
	switch {
	case failed == nil:
		return out.next(b, d.BatchSize), nil, saveDelivered(ctx, q, org, row, s, out)
	case errors.Is(failed, ErrGone):
		return stepStop, nil, disableGone(ctx, d, tx, org, row.ID)
	}
	return stepStop, failed, q.SinkFailed(ctx, dbq.SinkFailedParams{LastError: failed.Error(), ID: row.ID, OrgID: org})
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
func cutCursor(ctx context.Context, q *dbq.Queries, org uuid.UUID, s Stream, b Batch, used int) (Cursor, error) {
	if used == len(b.Events) {
		return Cursor{XID: b.NextXID, ID: b.NextID}, nil
	}
	e := b.Events[used-1]
	var xid uint64
	var err error
	if s == StreamQueries {
		xid, err = q.QueryEventXid(ctx, dbq.QueryEventXidParams{OrgID: org, ID: e.ID, CreatedAt: e.Time})
	} else {
		xid, err = q.AuditEventXid(ctx, dbq.AuditEventXidParams{OrgID: org, ID: e.ID, CreatedAt: e.Time})
	}
	return Cursor{XID: xid, ID: e.ID}, err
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
	var err error
	if s == StreamQueries {
		err = q.SinkDeliveredQueries(ctx, dbq.SinkDeliveredQueriesParams{CursorXid: out.to.XID, CursorID: out.to.ID,
			ChainHash: out.chain.Prev, ChainEventID: chainID, ID: row.ID, OrgID: org})
	} else {
		err = q.SinkDeliveredAudit(ctx, dbq.SinkDeliveredAuditParams{CursorXid: out.to.XID, CursorID: out.to.ID,
			ChainHash: out.chain.Prev, ChainEventID: chainID, ID: row.ID, OrgID: org})
	}
	if err != nil || s != lastStream(row.Categories) {
		return err
	}
	return q.SinkHealthy(ctx, dbq.SinkHealthyParams{ID: row.ID, OrgID: org})
}

// lastStream is the last stream Run reads for a sink of categories.
func lastStream(categories []string) Stream {
	if subscribed(categories, StreamQueries) {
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
