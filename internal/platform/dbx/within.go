package dbx

import (
	"context"
	"math"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// supportEndWait is how long a transaction may take from the first support access that it
// ends to its last statement, as in support_end_all.
const supportEndWait = 2 * time.Second

// limitStep saves a round trip before each of many short statements: the last one can
// take that much longer.
const limitStep = 50 * time.Millisecond

// EndingSupport returns tx to go on with for whoever is about to end the support access
// of user to org (uuid.Nil: to any, of anybody) and has more to do after that: while it
// waits, an owner who ends an access waits behind it (support_end_queue). When there is an
// access that still goes on, the statements from now on take supportEndWait together: the
// one that is over it fails, or the next one, no later than limitStep after it (SQLSTATE
// 57014). Else it is tx itself.
func EndingSupport(ctx context.Context, tx pgx.Tx, org, user uuid.UUID) (pgx.Tx, error) {
	var goesOn bool
	err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM membership WHERE support_request_id IS NOT NULL AND disabled_at IS NULL AND expires_at > now()
		AND ($1::uuid = $3::uuid OR org_id = $1) AND ($2::uuid = $3 OR user_id = $2))`, org, user, uuid.Nil).Scan(&goesOn)
	if err != nil || !goesOn {
		return tx, err
	}
	return Within(tx, supportEndWait), nil
}

// Within returns tx to go on with for whoever keeps others waiting: the statements from
// now on take limit together, as those of EndingSupport.
func Within(tx pgx.Tx, limit time.Duration) pgx.Tx {
	now := time.Now()
	return &within{Tx: tx, end: now.Add(limit), waits: limit, set: math.MaxInt64, last: now}
}

// Holding runs lock, one statement that takes what others wait for, and returns tx to go on
// with. All statements, with lock, take limit together, as those of Within. What the ones
// after lock wait for others takes waits together: the time from the start of a statement to
// that of the next one, without a round trip to the database, counts as a wait when it is
// limitStep or more. The round trip is measured first, on a statement that waits for nobody.
func Holding(ctx context.Context, tx pgx.Tx, limit, waits time.Duration, lock string, args ...any) (pgx.Tx, error) {
	now := time.Now()
	w := &within{Tx: tx, end: now.Add(limit), waits: waits, set: waits}
	if _, err := tx.Exec(ctx, timeoutIn(limit)); err != nil {
		return nil, err
	}
	w.trip = time.Since(now)
	b := &pgx.Batch{} // each statement in it has a time of its own
	b.Queue(lock, args...)
	b.Queue(timeoutIn(waits))
	if err := tx.SendBatch(ctx, b).Close(); err != nil {
		return nil, err
	}
	w.last = time.Now()
	return w, nil
}

func timeoutIn(d time.Duration) string {
	return "SET LOCAL statement_timeout = " + strconv.FormatInt(d.Milliseconds(), 10)
}

// overLimit fails as a statement does that statement_timeout ends: the transaction is
// aborted, so nobody commits a part of it who passes over the error. That is so outside a
// savepoint only: whoever rolls one back and passes over the error commits the rest.
const overLimit = "DO $$ BEGIN RAISE EXCEPTION 'no time is left for the transaction' USING ERRCODE = 'query_canceled'; END $$"

// within gives each statement what is left until end and of waits. It costs a round trip only
// when that is limitStep less than the limit that is set.
type within struct {
	pgx.Tx
	end              time.Time
	waits, set, trip time.Duration
	last             time.Time // the start of the last statement
}

func (w *within) limit(ctx context.Context) error {
	now := time.Now()
	if took := now.Sub(w.last) - w.trip; took >= limitStep {
		w.waits -= took
	}
	w.last = now
	left := min(w.end.Sub(now), w.waits)
	if left < time.Millisecond { // 0 would be no limit
		_, err := w.Tx.Exec(ctx, overLimit)
		return err
	}
	if left > w.set-limitStep {
		return nil
	}
	w.set = left
	_, err := w.Tx.Exec(ctx, timeoutIn(left))
	w.last = time.Now()
	return err
}

func (w *within) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := w.limit(ctx); err != nil {
		return pgconn.CommandTag{}, err
	}
	return w.Tx.Exec(ctx, sql, args...)
}

func (w *within) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := w.limit(ctx); err != nil {
		return nil, err
	}
	return w.Tx.Query(ctx, sql, args...)
}

func (w *within) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := w.limit(ctx); err != nil {
		return failedRow{err}
	}
	return w.Tx.QueryRow(ctx, sql, args...)
}

type failedRow struct{ err error }

func (r failedRow) Scan(...any) error { return r.err }

// Begin is a savepoint under the same limit.
func (w *within) Begin(ctx context.Context) (pgx.Tx, error) {
	if err := w.limit(ctx); err != nil {
		return nil, err
	}
	sp, err := w.Tx.Begin(ctx)
	return &within{Tx: sp, end: w.end, waits: w.waits, set: w.set, trip: w.trip, last: w.last}, err
}
