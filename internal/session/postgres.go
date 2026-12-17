package session

import "github.com/werbot/werbot/internal/session/dbq"

// newStore binds the queries to a dbx transaction or a dbx.Read.
func newStore(db dbq.DBTX) *dbq.Queries { return dbq.New(db) }
