package mysqltest

import "github.com/go-mysql-org/go-mysql/mysql"

// Column is a text result of one column name with one row per value, for
// Options.Results (SHOW GRANTS lines, a variable's value).
func Column(name string, values ...string) *mysql.Result {
	rows := make([][]any, len(values))
	for i, v := range values {
		rows[i] = []any{v}
	}
	return build([]string{name}, rows, false)
}

// build is a result of string columns names with rows (a value that is not
// a string is NULL) in the text or the binary protocol. It never takes a
// resultset from go-mysql's pool: Resultset.Reset keeps the fields of a
// closed resultset there, which BuildSimple*Resultset then refuses ("row
// types aren't consistent") in a process that also closes client results.
func build(names []string, rows [][]any, binary bool) *mysql.Result {
	rs := &mysql.Resultset{FieldNames: make(map[string]int, len(names))}
	for i, n := range names {
		rs.Fields = append(rs.Fields, &mysql.Field{Name: []byte(n), Type: mysql.MYSQL_TYPE_VAR_STRING, Charset: 33})
		rs.FieldNames[n] = i
	}
	for _, vs := range rows {
		var row []byte
		if binary { // header and NULL bitmap, offset 2
			row = make([]byte, 1+(len(names)+7+2)>>3)
		}
		for j, v := range vs {
			s, ok := v.(string)
			switch {
			case ok:
				row = append(row, mysql.PutLengthEncodedString([]byte(s))...)
			case binary:
				row[1+(j+2)>>3] |= 1 << ((j + 2) & 7)
			default:
				row = append(row, 0xfb)
			}
		}
		rs.RowDatas = append(rs.RowDatas, row)
	}
	return mysql.NewResult(rs)
}
