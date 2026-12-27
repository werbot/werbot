// Package rate counts requests per key in Postgres, in fixed or in sliding windows, so a
// limit holds across every replica on one database.
package rate

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// GCOlderThan is the age after which rate_limit.gc deletes a fixed window.
const GCOlderThan = 2 * time.Hour

// allowSQL counts one call of key in the window of now() and returns the
// window's count. $2 is the window length in seconds.
const allowSQL = `INSERT INTO rate_limit (key, window_start, count)
VALUES ($1, to_timestamp(floor(extract(epoch FROM now())::float8 / $2::float8) * $2::float8), 1)
ON CONFLICT (key, window_start) DO UPDATE SET count = rate_limit.count + 1
RETURNING count`

// Allow counts one call of key and reports whether it is within limit calls
// per window. It commits in its own transaction, so call it before and
// outside the caller's effect transaction: the count then survives a rollback.
// An error always comes with false (fail-closed).
func Allow(ctx context.Context, pool *pgxpool.Pool, key string, limit int, window time.Duration) (bool, error) {
	n, err := Count(ctx, pool, key, window)
	return err == nil && n <= limit, err
}

// Count is Allow for a caller that compares by itself: it returns how many calls of key the
// window has with this one. Two calls never get the same number, unless Undo took one back.
// The number means nothing when there is an error.
func Count(ctx context.Context, pool *pgxpool.Pool, key string, window time.Duration) (n int, err error) {
	err = dbx.System(ctx, pool, dbx.ReasonRate, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, allowSQL, key, window.Seconds()).Scan(&n)
	})
	return n, err
}

// AllowAsync is Allow in one round trip with an asynchronous commit
// (dbx.SystemAsync): a database crash may forget the counts of its last
// moments. Only the remote MCP guard uses it, on its hot path; logins, MFA
// and OAuth keep Allow.
func AllowAsync(ctx context.Context, pool *pgxpool.Pool, key string, limit int, window time.Duration) (bool, error) {
	var n int
	err := dbx.SystemAsync(pool, dbx.ReasonRate, func(r *dbx.Read) error {
		return r.QueryRow(ctx, allowSQL, key, window.Seconds()).Scan(&n)
	})
	if err != nil {
		return false, err
	}
	return n <= limit, nil
}

// Undo takes back one call of key that Allow has counted and that had no effect, from the last
// window of key. When that is a later one, the window of the call keeps the count instead: the
// calls that had an effect stay within the limits of both together.
func Undo(ctx context.Context, pool *pgxpool.Pool, key string) error {
	return dbx.System(ctx, pool, dbx.ReasonRate, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE rate_limit SET count = count - 1
			WHERE key = $1 AND count > 0 AND window_start = (SELECT max(window_start) FROM rate_limit WHERE key = $1)`, key)
		return err
	})
}

// GC deletes the windows that started more than olderThan ago, the calls of AllowSliding
// not before SlidingMax, and returns how many it deleted.
func GC(ctx context.Context, pool *pgxpool.Pool, olderThan time.Duration) (int64, error) {
	var n int64
	err := dbx.System(ctx, pool, dbx.ReasonRate, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `DELETE FROM rate_limit WHERE window_start < now() - make_interval(secs => $1)
			AND (NOT starts_with(key, $2) OR window_start < now() - make_interval(secs => $3))`, olderThan.Seconds(), slidingPrefix, SlidingMax.Seconds())
		n = tag.RowsAffected()
		return err
	})
	return n, err
}
