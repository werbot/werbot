package audit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/audit/export"
	"github.com/werbot/werbot/internal/platform/dbx"
	"github.com/werbot/werbot/sdk/recordings"
)

const (
	// orgTurnSlice is how long an organization deletes before the others get
	// their turn; it goes on after them.
	orgTurnSlice = 10 * time.Second
	// orgTurnLimit ends a turn that waits. It covers two statements of the
	// pool's 30 s.
	//
	// ponytail: a day that needs longer than 30 s, about 7 million query
	// events of one organization on the test machine, is rolled back in every
	// run and stays; delete by the hour if an organization gets there.
	orgTurnLimit = time.Minute
	// orgLockTimeout bounds a wait for a locked row or table.
	orgLockTimeout = "5s"

	day = 24 * time.Hour
)

// PlanKeep asks for the plan of an organization, before a transaction starts
// (Ruling T3-c). The function it returns gives, inside the transaction that
// deletes, how long the organization keeps its events: the shorter of setting
// and its plan, 0 for ever. After an error of either nothing is deleted.
type PlanKeep func(ctx context.Context, orgID uuid.UUID) (func(ctx context.Context, tx pgx.Tx, setting time.Duration) (time.Duration, error), error)

// OrgRetention deletes the audit and query events of the organizations whose
// plan keeps them shorter than the installation (Ruling C13). The month
// tables are shared, so it deletes rows, by UTC days, the oldest first.
type OrgRetention struct {
	pool    *pgxpool.Pool
	setting time.Duration // WERBOT_AUDIT_RETENTION, 0: for ever
	keep    PlanKeep      // nil: no plans
	holds   func(context.Context) ([]recordings.Window, error)
	logger  *slog.Logger
	slice   time.Duration // orgTurnSlice
	limit   time.Duration // orgTurnLimit
}

// NewOrgRetention returns the retention of the organizations of pool: setting
// is that of the installation (0 keeps everything), keep the plans (nil:
// none), holds the legal hold windows of every organization (nil: none).
func NewOrgRetention(pool *pgxpool.Pool, setting time.Duration, keep PlanKeep, holds func(context.Context) ([]recordings.Window, error), logger *slog.Logger) *OrgRetention {
	return &OrgRetention{pool: pool, setting: setting, keep: keep, holds: holds, logger: logger, slice: orgTurnSlice, limit: orgTurnLimit}
}

// errPlanLonger means that the term of the plan grew while a day was deleted.
var errPlanLonger = errors.New("the plan keeps longer now")

// eventTable is audit_event or query_event.
type eventTable struct {
	name   string
	stream export.Stream
	at     string // the column with the time of the event; created_at is when its row was written
}

var eventTables = [...]eventTable{
	{"audit_event", export.StreamAudit, "created_at"},
	{"query_event", export.StreamQueries, "t"},
}

// orgPass is one organization in one run.
type orgPass struct {
	id      uuid.UUID
	tables  [len(eventTables)]tablePass
	deleted int64
}

type tablePass struct {
	told  bool      // its sinks got export.gap
	until time.Time // told of the events before it: the run deletes no later ones
}

// Run gives every organization its turns until none has a day left to delete
// or ctx ends; the next run goes on (Ruling R6). The order is random and an
// error, logged, takes only its organization out of the run, so none that
// waits or fails keeps the others from their turn.
func (r *OrgRetention) Run(ctx context.Context, now time.Time) error {
	if r.keep == nil {
		return nil
	}
	queue, err := r.organizations(ctx)
	if err != nil {
		return fmt.Errorf("audit retention: organizations: %w", err)
	}
	for len(queue) > 0 && ctx.Err() == nil {
		o := queue[0]
		queue = queue[1:]
		more, err := r.turn(ctx, o, now)
		if more && err == nil {
			queue = append(queue, o)
			continue
		}
		if err != nil {
			r.logger.WarnContext(ctx, "audit retention: organization skipped", "org_id", o.id, "err", err)
		}
		if o.deleted > 0 {
			r.logger.InfoContext(ctx, "audit retention: events of an organization deleted", "org_id", o.id, "count", o.deleted)
		}
	}
	if len(queue) > 0 {
		r.logger.InfoContext(ctx, "audit retention: out of time, the next run goes on", "organizations", len(queue))
	}
	return nil
}

// organizations returns every organization, in random order.
func (r *OrgRetention) organizations(ctx context.Context) (orgs []*orgPass, err error) {
	err = dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, "SELECT id FROM organization ORDER BY random()")
		if err != nil {
			return err
		}
		orgs, err = pgx.CollectRows(rows, func(row pgx.CollectableRow) (*orgPass, error) {
			o := &orgPass{}
			return o, row.Scan(&o.id)
		})
		return err
	})
	return orgs, err
}

// turn deletes days of o for r.slice; more means that some may be left. The
// plan is that of the turn, the hold windows are read again for every day.
func (r *OrgRetention) turn(ctx context.Context, o *orgPass, now time.Time) (more bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, r.limit)
	defer cancel()
	start := time.Now()
	keep, err := r.keep(ctx, o.id)
	if err != nil {
		return false, err
	}
	cutoff := func(tx pgx.Tx) (time.Time, error) {
		d, err := keep(ctx, tx, r.setting)
		if err != nil || !r.shorter(d) {
			return time.Time{}, err
		}
		return utcDay(now.Add(-d)), nil
	}
	var before time.Time
	if err := dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
		before, err = cutoff(tx)
		return err
	}); err != nil || before.IsZero() {
		return false, err
	}
	for {
		more, err = r.deleteDays(ctx, o, cutoff)
		if err != nil || !more || time.Since(start) >= r.slice {
			return more, err
		}
	}
}

// shorter reports whether an organization that keeps its events for d loses
// some before the months of the installation do; 0 is for ever.
func (r *OrgRetention) shorter(d time.Duration) bool {
	return d > 0 && (r.setting == 0 || d < r.setting)
}

// deleteDays deletes the oldest day of both tables of o, a transaction each,
// up to cutoff and the holds; deleted is false when none was left.
func (r *OrgRetention) deleteDays(ctx context.Context, o *orgPass, cutoff func(pgx.Tx) (time.Time, error)) (deleted bool, err error) {
	for i, table := range eventTables {
		var windows []recordings.Window
		if r.holds != nil {
			if windows, err = r.holds(ctx); err != nil {
				return false, fmt.Errorf("hold windows: %w", err)
			}
		}
		var n int64
		pass := o.tables[i]
		if err := dbx.System(ctx, r.pool, dbx.ReasonRetention, func(tx pgx.Tx) (err error) {
			n, err = deleteByPlan(ctx, tx, o.id, table, &pass, cutoff, windows)
			return err
		}); err != nil {
			return false, fmt.Errorf("%s: %w", table.name, err)
		}
		o.tables[i] = pass
		o.deleted += n
		deleted = deleted || n > 0
	}
	return deleted, nil
}

// deleteByPlan is deleteDay up to cutoff. It asks for the cutoff again after
// the DELETE: a plan that was invalidated or keeps longer by then is an error,
// which rolls the day and its export.gap back.
func deleteByPlan(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, table eventTable, pass *tablePass, cutoff func(pgx.Tx) (time.Time, error), windows []recordings.Window) (int64, error) {
	before, err := cutoff(tx)
	if err != nil {
		return 0, err
	}
	n, err := deleteDay(ctx, tx, orgID, table, pass, before, windows)
	if err != nil || n == 0 {
		return 0, err
	}
	again, err := cutoff(tx)
	if err == nil && again.Before(before) {
		err = errPlanLonger
	}
	return n, err
}

// deleteDay deletes the rows of orgID in table of the UTC day of the oldest
// one, if that is before the time given and no window holds it. The first
// time in a run it tells the sinks of the organization what they lose, up to
// the end of the run (Ruling G11). A sink that is reset or gets another
// category later in the run is not told of the days deleted after that.
func deleteDay(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, table eventTable, pass *tablePass, before time.Time, windows []recordings.Window) (int64, error) {
	if pass.told && pass.until.Before(before) {
		before = pass.until
	}
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '"+orgLockTimeout+"'"); err != nil {
		return 0, err
	}
	oldest, event, err := oldestDay(ctx, tx, orgID, table, before, len(windows) > 0)
	if err != nil {
		return 0, err
	}
	before = beforeHolds(windows, orgID, event, before)
	if !oldest.Before(before) {
		return 0, nil
	}
	if !pass.told {
		sinks, err := dbq.New(tx).ListSinkCursors(ctx)
		if err != nil {
			return 0, err
		}
		sinks = slices.DeleteFunc(sinks, func(s dbq.ListSinkCursorsRow) bool { return s.OrgID != orgID })
		if err := writeGaps(ctx, tx, table.name, table.stream, before, sinks); err != nil {
			return 0, err
		}
		pass.told, pass.until = true, before
	}
	from := utcDay(oldest)
	to := from.Add(day)
	if before.Before(to) {
		to = before
	}
	tag, err := tx.Exec(ctx, "DELETE FROM "+table.name+" WHERE org_id = $1 AND created_at >= $2 AND created_at < $3", orgID, from, to)
	return tag.RowsAffected(), err
}

// oldestDay returns when the oldest row of orgID in table was written and, if
// there are holds, the earliest time of an event written on that UTC day: an
// event of query_event can be written days after it happened. Without a row
// before the time given oldest is that time.
func oldestDay(ctx context.Context, tx pgx.Tx, orgID uuid.UUID, table eventTable, before time.Time, holds bool) (oldest, event time.Time, err error) {
	err = tx.QueryRow(ctx, "SELECT created_at FROM "+table.name+" WHERE org_id = $1 AND created_at < $2 ORDER BY created_at LIMIT 1",
		orgID, before).Scan(&oldest)
	if errors.Is(err, pgx.ErrNoRows) {
		return before, before, nil
	}
	if err != nil || !holds {
		return oldest, oldest, err
	}
	err = tx.QueryRow(ctx, "SELECT min("+table.at+") FROM "+table.name+" WHERE org_id = $1 AND created_at >= $2 AND created_at < $3",
		orgID, oldest, utcDay(oldest).Add(day)).Scan(&event)
	return oldest, event, err
}

// beforeHolds moves before back to the start of the earliest hold window of
// orgID that ends after event, the oldest one left; an open start leaves
// nothing to delete. A window without an organization holds every one.
func beforeHolds(windows []recordings.Window, orgID uuid.UUID, event, before time.Time) time.Time {
	for _, w := range windows {
		if w.OrgID != orgID && w.OrgID != uuid.Nil || !w.To.IsZero() && w.To.Before(event) {
			continue
		}
		if w.From.Before(before) {
			before = w.From
		}
	}
	return before
}

func utcDay(t time.Time) time.Time { return t.UTC().Truncate(day) }
