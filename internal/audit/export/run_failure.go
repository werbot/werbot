package export

import (
	"context"
	"errors"
	"runtime/debug"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/audit/dbq"
	"github.com/werbot/werbot/internal/platform/dbx"
)

// errPanic is the recorded and returned text of a panic during a batch.
var errPanic = errors.New("export: internal error")

// recovered runs fn and turns a panic into errPanic, so the batch rolls
// back and the sink records the failure; the panic goes to the log.
func recovered(ctx context.Context, d Deps, sinkID uuid.UUID, fn func(pgx.Tx) error) func(pgx.Tx) error {
	return func(tx pgx.Tx) (err error) {
		defer func() {
			if r := recover(); r != nil {
				d.Logger.ErrorContext(ctx, "audit export panicked", "sink", sinkID, "panic", r, "stack", string(debug.Stack()))
				err = errPanic
			}
		}()
		return fn(tx)
	}
}

// recordFailure records a failure that rolled the batch back (database
// error or panic) on the sink in a new transaction, so the sink still gets
// failing_since and its alert. The text is fixed or a SQLSTATE, never row
// data. A cancelled run (shutdown, job timeout) records nothing.
func recordFailure(ctx context.Context, d Deps, org, sinkID uuid.UUID, cause error) {
	if ctx.Err() != nil {
		return
	}
	_ = dbx.InOrg(ctx, d.Pool, org, uuid.Nil, func(tx pgx.Tx) error {
		q := dbq.New(tx)
		if locked, err := q.TryLockSink(ctx, sinkID); err != nil || !locked {
			return err
		}
		return q.SinkFailed(ctx, dbq.SinkFailedParams{LastError: failureText(cause), ID: sinkID, OrgID: org})
	})
}

// failureText is the recorded text of a rolled-back batch.
func failureText(err error) string {
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok {
		return "export: database error (SQLSTATE " + pe.Code + ")"
	}
	if errors.Is(err, errPanic) {
		return errPanic.Error()
	}
	return "export: database error"
}
