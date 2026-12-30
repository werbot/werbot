package audit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/internal/platform/metrics"
	"github.com/werbot/werbot/sdk/recordings"
)

// monthTable is a monthly table of audit_event or query_event. Names are
// matched by it before they are put in SQL.
var monthTable = regexp.MustCompile(`^(audit_event|query_event)_(\d{6})$`)

// Retention drops the monthly partitions of audit_event and query_event that
// ended at least the retention ago (WERBOT_AUDIT_RETENTION), whole UTC months
// only, and tells every sink what it had not delivered (export.gap).
//
// Ruling C12: dropping an attached partition takes ACCESS EXCLUSIVE on the
// parent and would queue every audit write behind the open export
// transactions. Each partition is therefore detached concurrently first
// (writers never wait) and only the detached table is dropped.
type Retention struct {
	pool      *pgxpool.Pool
	retention time.Duration
	holds     *Holds
	metrics   *metrics.Registry
	logger    *slog.Logger

	searchLimit time.Duration // heldSearchLimit
}

// NewRetention returns the retention of pool; retention 0 keeps everything.
// holds are the legal holds of every organization (nil: none): the tables are
// shared, so a hold keeps the month for all of them. reg counts the months kept.
func NewRetention(pool *pgxpool.Pool, retention time.Duration, holds *Holds, reg *metrics.Registry, logger *slog.Logger) *Retention {
	return &Retention{pool: pool, retention: retention, holds: holds, metrics: reg, logger: logger, searchLimit: heldSearchLimit}
}

// organizationLockTimeout bounds every wait of retention for a lock: the
// month tables keep their FK to organization, so the end of a detach and the
// drop lock organization, and every writer of it (and, for the drop, every
// audit write) queues behind the wait (Ruling T9-c).
const organizationLockTimeout = "1s"

// Why a month that is due stays.
const (
	keptHeld    = "held"    // a legal hold covers it, or an event in it
	keptTimeout = "timeout" // the search for held events took longer than heldSearchLimit
	keptBusy    = "busy"    // holds were being set, or a lock was not to be had until the run ended
)

// heldSearchLimit bounds the search for held events in one month. No lock on the holds
// is taken meanwhile.
//
// ponytail: audit events have no index by their own time, so about 20 million of an
// organization with a hold reach it in one month; such a month stays until the hold is
// released. An index on (org_id) for the late kinds would end that.
const heldSearchLimit = 30 * time.Second

var errSearchLimit = errors.New("the search for held events took too long")

// month is the table of one UTC month; its eventTable has the name of the partition.
type month struct {
	eventTable
	parent string
	end    time.Time
}

func (m month) start() time.Time { return m.end.AddDate(0, -1, 0) }

// Run drops every monthly table that ended at or before now - retention (0: none), unless
// a legal hold covers the month or an event in it. When the holds cannot be read
// it drops nothing, and a month that cannot be searched in time stays. It also
// finishes the tables an interrupted run left detach-pending or detached (Ruling
// G6): one that is kept, or not due any more, becomes a partition again. A month
// that fails does not keep the others from their turn.
func (r *Retention) Run(ctx context.Context, now time.Time) error {
	var tables []dbq.ListMonthTablesRow
	if err := dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		tables, err = dbq.New(tx).ListMonthTables(ctx)
		return err
	}); err != nil {
		return fmt.Errorf("audit retention: %w", err)
	}
	cutoff := now.Add(-r.retention)
	var errs error
	for _, t := range tables {
		m, ok := monthOf(t.Name)
		if !ok {
			continue
		}
		var err error
		if r.retention > 0 && !m.end.After(cutoff) {
			err = r.finish(ctx, m)
		} else if !t.Attached {
			err = r.attach(ctx, m)
		}
		if err != nil {
			errs = errors.Join(errs, fmt.Errorf("audit retention: %s: %w", t.Name, err))
		}
		if ctx.Err() != nil {
			errs = errors.Join(errs, ctx.Err())
			break
		}
	}
	return errs
}

// finish drops the due month m or leaves it as a partition, and reports which.
func (r *Retention) finish(ctx context.Context, m month) error {
	kept, err := r.dropFree(ctx, m)
	if err == nil && kept != "" {
		err = retryLock(ctx, func() error { return r.attach(ctx, m) })
	}
	if isLockTimeout(err) {
		kept = keptBusy
	}
	if err == nil || kept != "" {
		r.report(ctx, m.name, kept)
	}
	return err
}

// report logs what became of the due table name and counts it when it was kept.
func (r *Retention) report(ctx context.Context, name, kept string) {
	switch kept {
	case "":
		r.logger.InfoContext(ctx, "audit retention: partition dropped", "table", name)
		return
	case keptHeld:
		r.logger.InfoContext(ctx, "audit retention: partition kept for a legal hold", "table", name)
	default:
		r.logger.WarnContext(ctx, "audit retention: partition kept, it could not be checked or locked in time", "table", name, "reason", kept)
	}
	r.metrics.Counter("werbot_audit_retention_kept_total", "Months of audit or query events that audit.retention kept although due.", "reason", kept).Inc()
}

// dropTries is how often a run starts again with a month because of a new hold.
const dropTries = 3

// dropFree drops m unless it is held; kept says why it stays. The search runs
// before the drop and without a lock, however long it takes: a month that is over
// gets no new events, so in the end only the holds have to be the same.
func (r *Retention) dropFree(ctx context.Context, m month) (kept string, err error) {
	for range dropTries {
		var seen []recordings.Window
		if seen, err = r.search(ctx, m); err == nil {
			err = r.drop(ctx, m, seen)
		}
		switch {
		case err == nil:
			return "", nil
		case errors.Is(err, errHeld):
			return keptHeld, nil
		case errors.Is(err, errSearchLimit):
			return keptTimeout, nil
		case errors.Is(err, errHoldsBusy):
			return keptBusy, nil
		case !errors.Is(err, errNewHold):
			return "", err
		}
	}
	return keptBusy, nil
}

// search returns the holds when none of them covers m or an event in it, else errHeld.
// errNewHold: one was set during the search.
func (r *Retention) search(ctx context.Context, m month) ([]recordings.Window, error) {
	windows, err := r.holds.windows(ctx)
	if err != nil {
		return nil, err
	}
	held := overlap(windows, m.start(), m.end)
	if !held {
		if held, err = r.searchRows(ctx, m, windows); err != nil {
			return nil, err
		}
	}
	if held {
		return nil, errHeld
	}
	again, err := r.holds.windows(ctx)
	if err == nil && len(without(again, windows)) > 0 {
		err = errNewHold
	}
	return windows, err
}

// searchRows is heldRow for m within searchLimit, else errSearchLimit.
func (r *Retention) searchRows(ctx context.Context, m month, windows []recordings.Window) (held bool, err error) {
	err = dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		if _, err := tx.Exec(ctx, "SELECT set_config('statement_timeout', $1, true)", strconv.FormatInt(r.searchLimit.Milliseconds(), 10)); err != nil {
			return err
		}
		held, err = heldRow(ctx, tx, m.eventTable, windows, "")
		return err
	})
	if isStatementTimeout(err) && ctx.Err() == nil {
		err = errSearchLimit
	}
	return held, err
}

// overlap reports whether a window intersects the month [start, end); a zero
// From (the earliest time) or To is an open bound.
func overlap(windows []recordings.Window, start, end time.Time) bool {
	return slices.ContainsFunc(windows, func(w recordings.Window) bool {
		return w.From.Before(end) && (w.To.IsZero() || w.To.After(start))
	})
}

// monthOf returns the month of a monthly table.
func monthOf(name string) (month, bool) {
	match := monthTable.FindStringSubmatch(name)
	if match == nil {
		return month{}, false
	}
	start, err := time.Parse("200601", match[2])
	if err != nil {
		return month{}, false
	}
	m := month{parent: match[1], end: start.AddDate(0, 1, 0)}
	m.eventTable = eventTables[slices.IndexFunc(eventTables[:], func(t eventTable) bool { return t.name == m.parent })]
	m.name = name
	return m, true
}

// drop reads every sink's cursors, detaches the table, then in one
// transaction writes the gaps, locks the holds and drops it (Rulings C12, G6). The
// cursors are read once, before the detach: a delivery after it can only make a count
// larger, so every count is an upper bound, retries included (Ruling T9-c).
// The drop is the point of no return: when it fails, or a hold that is not in seen
// was set (errNewHold), the table becomes a partition again. If that fails too, the next
// run does it.
func (r *Retention) drop(ctx context.Context, m month, seen []recordings.Window) error {
	var sinks []dbq.ListSinkCursorsRow
	if err := dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		sinks, err = dbq.New(tx).ListSinkCursors(ctx)
		return err
	}); err != nil {
		return err
	}
	if err := retryLock(ctx, func() error { return r.detach(ctx, m) }); err != nil {
		return err
	}
	err := retryLock(ctx, func() error {
		return dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+organizationLockTimeout+"'"); err != nil {
				return err
			}
			// As werbot_system: system_all lets writeGaps read the table
			// under FORCE ROW LEVEL SECURITY, and the drop goes through the
			// SECURITY DEFINER function (Ruling C8).
			if err := writeGaps(ctx, tx, m.name, m.stream, m.end, sinks); err != nil {
				return err
			}
			if err := r.lockHolds(ctx, tx, seen); err != nil {
				return err
			}
			_, err := tx.Exec(ctx, "SELECT werbot_drop_month_partition($1)", m.name)
			return err
		})
	})
	if err == nil {
		return nil
	}
	back, cancel := context.WithTimeout(context.WithoutCancel(ctx), attachTimeout)
	defer cancel()
	return errors.Join(err, r.attach(back, m))
}

// attachTimeout bounds the attach after a failed drop, also when the run is over.
const attachTimeout = 5 * time.Second

// lockHolds keeps the holds as they are until tx ends and returns errNewHold when one
// is not in seen. The drop locks organization, so that comes first: whoever changes a hold
// with organization locked waits here, not in a deadlock, because the lock on the holds
// does not wait. One small read is all that happens before the drop.
func (r *Retention) lockHolds(ctx context.Context, tx pgx.Tx, seen []recordings.Window) error {
	if r.holds == nil {
		return nil
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE organization IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	added, err := r.holds.lock(ctx, tx, seen)
	if err == nil && len(added) > 0 {
		err = errNewHold
	}
	return err
}
