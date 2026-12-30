package identity

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/identity/dbq"
)

// newStore binds the queries to db, which is always a dbx transaction.
func newStore(db dbq.DBTX) *dbq.Queries { return dbq.New(db) }

// isUniqueViolation reports a unique_violation (SQLSTATE 23505).
func isUniqueViolation(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "23505"
}

// violatedIndex is the unique index that err violates, "" for any other error.
func violatedIndex(err error) string {
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok && isUniqueViolation(err) {
		return pgErr.ConstraintName
	}
	return ""
}

// isForeignKeyViolation reports a foreign_key_violation (SQLSTATE 23503).
func isForeignKeyViolation(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "23503"
}
