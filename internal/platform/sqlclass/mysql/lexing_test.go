package mysql

import "testing"

func TestUnsafeLexing(t *testing.T) {
	for _, c := range []struct {
		mode, charset string
		unsafe        bool
	}{
		{"STRICT_TRANS_TABLES,NO_ENGINE_SUBSTITUTION", "utf8mb4", false},
		{"", "latin1", false},
		{"ONLY_FULL_GROUP_BY", "binary", false},
		{"", "cp1251", false}, // a session charset outside the SET allow-list that never holds 0x5C in a character
		{"NO_BACKSLASH_ESCAPES", "utf8mb4", true},
		{"strict_trans_tables,no_backslash_escapes", "utf8mb4", true},
		{"REAL_AS_FLOAT,PIPES_AS_CONCAT,ANSI_QUOTES,IGNORE_SPACE,ONLY_FULL_GROUP_BY,ANSI", "utf8mb4", true},
		{"ANSI_QUOTES", "utf8mb4", true},
		{"ORACLE", "utf8mb4", true},
		{"MSSQL", "utf8mb4", true},
		{"DB2", "utf8mb4", true},
		{"POSTGRESQL", "utf8mb4", true},
		{"MAXDB", "utf8mb4", true},
		{"", "big5", true},
		{"", "cp932", true},
		{"", "GBK", true},
		{"", "gb18030", true},
		{"", "sjis", true},
	} {
		if got := UnsafeLexing(c.mode, c.charset); got != c.unsafe {
			t.Errorf("UnsafeLexing(%q, %q) = %v", c.mode, c.charset, got)
		}
	}
}
