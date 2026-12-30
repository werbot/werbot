package rate

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// Limit is at most N calls in any Window, which is at most SlidingMax.
type Limit struct {
	N      int
	Window time.Duration
}

// SlidingMax is how long rate_limit.gc keeps the calls that AllowSliding has counted.
const SlidingMax = 24 * time.Hour

// slidingPrefix marks the keys of AllowSliding, whose window_start is the time of a call.
const slidingPrefix = "sliding:"

// slidingLockWait is how long a call waits for the others with its key.
const slidingLockWait = 2 * time.Second

// AllowSliding is Allow for limits that hold in every window, wherever it starts: it keeps the
// time of each allowed call for SlidingMax. A refused call counts nowhere, and again is when the
// next one is allowed. Calls with one key wait for each other, for slidingLockWait and in a
// transaction of their own; of two at the last place one passes. An error always comes with
// false (fail-closed). Each allowed call takes a row: it is for small limits.
func AllowSliding(ctx context.Context, pool *pgxpool.Pool, key string, limits ...Limit) (ok bool, again time.Time, err error) {
	key = slidingPrefix + key
	err = dbx.WithLockWait(ctx, slidingLockWait, func(ctx context.Context) error {
		return dbx.System(ctx, pool, dbx.ReasonRate, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", key); err != nil {
				return err
			}
			var now time.Time
			var past []time.Time
			if err := tx.QueryRow(ctx, `SELECT clock_timestamp(), ARRAY(SELECT window_start FROM rate_limit
				WHERE key = $1 ORDER BY window_start DESC LIMIT $2)`, key, most(limits)).Scan(&now, &past); err != nil {
				return err
			}
			if again = nextAllowed(now, past, limits); !again.IsZero() {
				return nil
			}
			_, err := tx.Exec(ctx, "INSERT INTO rate_limit (key, window_start, count) VALUES ($1, $2, 1)", key, now)
			return err
		})
	})
	if err != nil {
		return false, time.Time{}, err
	}
	return again.IsZero(), again, nil
}

// most is the largest N of limits: older calls decide nothing.
func most(limits []Limit) (n int) {
	for _, l := range limits {
		n = max(n, l.N)
	}
	return n
}

// nextAllowed is when limits allow one more call after those of past, the newest first; zero
// for now.
func nextAllowed(now time.Time, past []time.Time, limits []Limit) (again time.Time) {
	for _, l := range limits {
		if len(past) < l.N {
			continue
		}
		if free := past[l.N-1].Add(l.Window); free.After(now) && free.After(again) {
			again = free
		}
	}
	return again
}
