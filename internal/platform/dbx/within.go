package dbx

import (
	"context"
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
	return &within{Tx: tx, end: time.Now().Add(limit)}
}

// overLimit fails as a statement does that statement_timeout ends: the transaction is
// aborted, so nobody commits a part of it who passes over the error. That is so outside a
// savepoint only: whoever rolls one back and passes over the error commits the rest.
const overLimit = "DO $$ BEGIN RAISE EXCEPTION 'no time is left for the transaction' USING ERRCODE = 'query_canceled'; END $$"

// within gives each statement what is left until end, by the last limit that it has set.
type within struct {
	pgx.Tx
	end, set time.Time
}

func (w *within) limit(ctx context.Context) error {
	if time.Since(w.set) < limitStep {
		return nil
	}
	w.set = time.Now()
	sql := overLimit
	if left := w.end.Sub(w.set).Milliseconds(); left > 0 { // 0 would be no limit
		sql = "SET LOCAL statement_timeout = " + strconv.FormatInt(left, 10)
	}
	_, err := w.Tx.Exec(ctx, sql)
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
	return &within{Tx: sp, end: w.end}, err
}
