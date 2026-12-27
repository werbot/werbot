package dbx

import (
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Lost reports whether err says that the database cannot be reached, takes no changes now or
// has not answered in time: it says nothing about what was asked. When it comes from a COMMIT, nobody knows whether
// that went through. A canceled caller is not one of these.
func Lost(err error) bool {
	if errors.Is(err, context.Canceled) {
		return false
	}
	if _, ok := errors.AsType[*pgconn.ConnectError](err); ok { // whatever the server said to refuse it
		return true
	}
	if pg, ok := errors.AsType[*pgconn.PgError](err); ok {
		// read_only_sql_transaction (a primary that has stepped down), admin_shutdown,
		// crash_shutdown, cannot_connect_now, too_many_connections; class 08: connection
		return strings.HasPrefix(pg.Code, "08") || slices.Contains([]string{"25006", "57P01", "57P02", "57P03", "53300"}, pg.Code)
	}
	_, broken := errors.AsType[net.Error](err) // context.DeadlineExceeded too
	return broken || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, pgconn.ErrConnClosed)
}

// Repeatable is a begin for Again that tries again after a lost database too. fn has to find
// out by itself what an earlier try has left, as that one may have committed.
func Repeatable(begin func(context.Context, func(pgx.Tx) error) error) func(context.Context, func(pgx.Tx) error) error {
	return func(ctx context.Context, fn func(pgx.Tx) error) error {
		err := begin(ctx, fn)
		if ctx.Err() == nil && Lost(err) {
			return lostTry{err}
		}
		return err
	}
}

// lostTry has the SQLSTATE of a wait that was given up, for Again (apperr.IsBusy).
type lostTry struct{ error }

func (e lostTry) Unwrap() error  { return e.error }
func (lostTry) SQLState() string { return "55P03" }
