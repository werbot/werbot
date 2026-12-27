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

// partitionAttempts bounds the retries of EnsurePartitions after a lock timeout.
const partitionAttempts = 3

// lockNotAvailable is SQLSTATE lock_not_available (lock_timeout).
const lockNotAvailable = "55P03"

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
	var err error
	for range partitionAttempts {
		if err = ensurePartitions(ctx, pool); !isLockTimeout(err) {
			break
		}
	}
	if err != nil {
		return fmt.Errorf("audit partitions: %w", err)
	}
	return nil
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
