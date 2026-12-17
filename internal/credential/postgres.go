package credential

import (
	"errors"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/werbot/werbot/internal/credential/dbq"
)

// newStore binds the queries to db, which is always a dbx transaction.
func newStore(db dbq.DBTX) *dbq.Queries { return dbq.New(db) }

// isForeignKeyViolation reports SQLSTATE 23503.
func isForeignKeyViolation(err error) bool {
	pgErr, ok := errors.AsType[*pgconn.PgError](err)
	return ok && pgErr.Code == "23503"
}
