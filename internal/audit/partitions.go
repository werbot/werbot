package audit

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/werbot/werbot/internal/platform/dbx"
)

// partitionsLock serializes EnsurePartitions across replicas: "WERBOT" + 3,
// next after identity's setupLock.
const partitionsLock int64 = 0x574552424f540003

// lockAttempts bounds the retries of retryLocks.
const lockAttempts = 3

// lockNotAvailable is SQLSTATE lock_not_available (lock_timeout).
const lockNotAvailable = "55P03"

// deadlockDetected is SQLSTATE deadlock_detected.
const deadlockDetected = "40P01"

// queryCanceled is SQLSTATE query_canceled (statement_timeout).
const queryCanceled = "57014"

// EnsurePartitions creates the missing monthly partitions of audit_event and
// query_event from the current UTC month through three months ahead.
//
// ATTACH PARTITION copies the FK to organization and takes SHARE ROW
// EXCLUSIVE on it, so the transaction is short and waits at most 5 s for any
// lock: every organization writer would queue behind a longer wait. A lock
// timeout is retried. werbot_month_partitions checks, then creates, so
// concurrent callers (bootstrap and the job on several replicas) are
// serialized by an advisory lock.
func EnsurePartitions(ctx context.Context, pool *pgxpool.Pool) error {
	if err := retryLocks(func() error { return ensurePartitions(ctx, pool) }); err != nil {
		return fmt.Errorf("audit partitions: %w", err)
	}
	return nil
}

// retryLocks repeats fn after a lock timeout or a deadlock, at most lockAttempts times in all.
func retryLocks(fn func() error) (err error) {
	for range lockAttempts {
		if err = fn(); !isLockTimeout(err) && !hasCode(err, deadlockDetected) {
			break
		}
	}
	return err
}

func ensurePartitions(ctx context.Context, pool *pgxpool.Pool) error {
	return dbx.System(ctx, pool, dbx.ReasonPartitions, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout = '5s'"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", partitionsLock); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `SELECT werbot_month_partitions('audit_event', now(), now() + interval '3 months');
SELECT werbot_month_partitions('query_event', now(), now() + interval '3 months')`)
		return err
	})
}

func isLockTimeout(err error) bool { return hasCode(err, lockNotAvailable) }

func isStatementTimeout(err error) bool { return hasCode(err, queryCanceled) }

func hasCode(err error, code string) bool {
	pe, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pe.Code == code
}
