package mysqltest

import "github.com/go-mysql-org/go-mysql/mysql"

// Column is a text result of one column name with one row per value, for
// Options.Results (SHOW GRANTS lines, a variable's value).
func Column(name string, values ...string) *mysql.Result {
	rows := make([][]any, len(values))
	for i, v := range values {
		rows[i] = []any{v}
	}
	rs, err := mysql.BuildSimpleTextResultset([]string{name}, rows)
	if err != nil {
		panic(err) // only for values of an unsupported type
	}
	return mysql.NewResult(rs)
}
