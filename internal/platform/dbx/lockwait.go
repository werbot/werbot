package dbx

import (
	"context"
	"strconv"
	"sync/atomic"
	"time"
)

// lockWait is the limit of WithLockWait; over: its fn has returned.
type lockWait struct {
	ms   int64
	over atomic.Bool
}

type lockWaitKey struct{}

// WithLockWait runs fn. Each transaction that is opened with the ctx of fn gives
// up a wait for a lock after wait (SQLSTATE 55P03), a wait in its COMMIT included, unless
// the connection has a shorter lock_timeout of its own. One that is opened after the end of
// fn, by work that kept the ctx, has the ordinary limit.
func WithLockWait(ctx context.Context, wait time.Duration, fn func(ctx context.Context) error) error {
	w := &lockWait{ms: wait.Milliseconds()}
	defer w.over.Store(true)
	return fn(context.WithValue(ctx, lockWaitKey{}, w))
}

// setLockWait is what a transaction of ctx adds to its BEGIN: "" without WithLockWait.
func setLockWait(ctx context.Context) string {
	if limit := limitLockWait(ctx); limit != "" {
		return "; " + limit
	}
	return ""
}

// limitLockWait is the statement that sets the limit of WithLockWait in ctx, "" without one.
func limitLockWait(ctx context.Context) string {
	w, ok := ctx.Value(lockWaitKey{}).(*lockWait)
	if !ok || w.over.Load() {
		return ""
	}
	return lower("lock_timeout", w.ms)
}

// lower is the statement that sets the timeout of the transaction to ms, unless the one in
// force is shorter. 0 is none. Never pass a caller-supplied string.
func lower(timeout string, ms int64) string {
	limit := strconv.FormatInt(ms, 10)
	return "SELECT set_config('" + timeout + "', '" + limit + "', true) WHERE current_setting('" + timeout + "')::interval NOT BETWEEN '1ms' AND '" + limit + "ms'"
}
