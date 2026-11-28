package mysqlconnector

import (
	"slices"
	"strings"

	sqlmysql "github.com/werbot/werbot/internal/platform/sqlclass/mysql"
)

// lexingQuery reads the settings the database lexes the session's texts
// with.
const lexingQuery = "SELECT @@SESSION.sql_mode, @@SESSION.character_set_client"

// unsafeCharsets can hold the byte 0x5C (backslash) inside a multibyte
// character.
var unsafeCharsets = []string{"big5", "cp932", "gbk", "gb18030", "sjis"}

// lexingUnsafe reads the session's sql_mode and character_set_client from
// the database: true when the classifier, which lexes as the default
// modes and an ASCII-safe charset, could split a text unlike the database.
// A state it cannot read is unsafe.
func (d *dbSide) lexingUnsafe() (bool, error) {
	row, err := d.row(lexingQuery)
	if err != nil {
		return true, err
	}
	if len(row) != 2 {
		return true, errMalformed
	}
	return unsafeLexing(row[0], row[1]), nil
}

// unsafeLexing reports a sql_mode holding a mode the classifier does not
// lex alike or an unsafe character set.
func unsafeLexing(mode, charset string) bool {
	return sqlmysql.UnsafeSQLMode(mode) || slices.ContainsFunc(unsafeCharsets, func(c string) bool { return strings.EqualFold(c, charset) })
}
