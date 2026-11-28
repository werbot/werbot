package mysqlconnector

import (
	sqlmysql "github.com/werbot/werbot/internal/platform/sqlclass/mysql"
)

// lexingQuery reads the settings the database lexes the session's texts
// with, and the session's database.
const lexingQuery = "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client, DATABASE()"

// lexing reads the session's sql_mode, character_set_client and database
// from the database: unsafe when the classifier, which lexes as the
// default modes and an ASCII-safe charset, could split a text unlike the
// database; db is "" without a database. A state it cannot read is unsafe.
func (d *dbSide) lexing() (unsafe bool, db string, err error) {
	row, err := d.row(lexingQuery)
	if err != nil {
		return true, "", err
	}
	switch len(row) { // a NULL DATABASE() is no value
	case 3:
		db = row[2]
	case 2:
	default:
		return true, "", errMalformed
	}
	return sqlmysql.UnsafeLexing(row[0], row[1]), db, nil
}
