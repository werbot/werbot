package app

import (
	"cmp"
	"context"
	"errors"
	"log/slog"

	"connectrpc.com/connect"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/platform/apperr"
)

const (
	// retryAfter is the Retry-After of an answer that asks for another try, in seconds.
	retryAfter = "5"
	// queryCanceled is the SQLSTATE of a statement that statement_timeout ended.
	queryCanceled = "57014"
)

// answerErrors is answered for every public method.
func answerErrors(logger *slog.Logger) connect.UnaryInterceptorFunc {
	return func(next connect.UnaryFunc) connect.UnaryFunc {
		return func(ctx context.Context, req connect.AnyRequest) (connect.AnyResponse, error) {
			res, err := next(ctx, req)
			return res, answered(ctx, logger, req.Spec().Procedure, err)
		}
	}
}

// answered is what the caller of procedure gets for err: when the database gave up a wait or cut
// a statement, "busy, try again later" (apperr.Busy), whatever the handler made of it, as the
// transaction is undone. A method of several transactions may have finished one before: it has
// words of its own for that, or finds its work done when it is called again. The masked cause of
// that, and of any other CodeInternal, is logged. The gateway has methods of its own, which this
// is not for: it takes Unavailable for an outage of the server.
func answered(ctx context.Context, logger *slog.Logger, procedure string, err error) error {
	ce := (*connect.Error)(nil)
	if !errors.As(err, &ce) {
		return err
	}
	internal, unavailable := ce.Code() == connect.CodeInternal, ce.Code() == connect.CodeUnavailable
	own := errors.Is(ce, apperr.ErrUnavailable) // it has words of its own
	cause := cmp.Or(errors.Unwrap(ce.Unwrap()), ce.Unwrap())
	switch {
	case (internal || unavailable) && !own && ctx.Err() == nil && apperr.IsBusy(ce):
		logBusy(ctx, logger, procedure, cause)
		err = apperr.Busy(cause)
		errors.As(err, &ce)
	case internal:
		logger.ErrorContext(ctx, "rpc failed", "procedure", procedure, "err", cause)
		return err
	case !own || !unavailable: // calls may share it
		return err
	}
	ce.Meta().Set("Retry-After", retryAfter)
	return err
}

// logBusy logs err, for which apperr.IsBusy is true: a wait for a lock that was given up, or a
// statement that was cut. The second can be a slow query as well as a long wait, and PostgreSQL
// says which only when it waited for the lock of a row (waited_for).
func logBusy(ctx context.Context, logger *slog.Logger, procedure string, err error) {
	if pe, ok := errors.AsType[*pgconn.PgError](err); ok && pe.Code == queryCanceled {
		logger.ErrorContext(ctx, "rpc given up, a statement took longer than its limit", "procedure", procedure, "waited_for", pe.Where, "err", err)
		return
	}
	logger.WarnContext(ctx, "rpc given up, the database is busy", "procedure", procedure, "err", err)
}
