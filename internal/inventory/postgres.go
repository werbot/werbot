package inventory

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/inventory/dbq"
)

// newStore binds the queries to db, which is always a dbx transaction.
func newStore(db dbq.DBTX) *dbq.Queries { return dbq.New(db) }

func pgCode(err error, code string) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == code
}

// isUniqueViolation reports SQLSTATE 23505.
func isUniqueViolation(err error) bool { return pgCode(err, "23505") }

// isConstraintViolation reports a violation of the named constraint.
func isConstraintViolation(err error, name string) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.ConstraintName == name
}

// isForeignKeyViolation reports SQLSTATE 23503.
func isForeignKeyViolation(err error) bool { return pgCode(err, "23503") }
