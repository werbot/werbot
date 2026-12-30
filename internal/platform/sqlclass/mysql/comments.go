package mysql

import "strings"

// conditional reports an executable comment the target server may read as a
// plain comment (/*!NNNNN above its version, /*T! TiDB-only, /*M! on MySQL):
// such a comment ends at its first "*/", which the parser may see inside a
// literal or a comment of the code, so the server can run statements the
// parser does not see. An unversioned /*! is code on both servers.
func conditional(sql string) bool {
	for i := strings.Index(sql, "/*"); i >= 0; i = next(sql, i) {
		rest := sql[i+2:]
		if strings.HasPrefix(rest, "T!") || strings.HasPrefix(rest, "M!") || strings.HasPrefix(rest, "m!") ||
			(len(rest) > 1 && rest[0] == '!' && '0' <= rest[1] && rest[1] <= '9') {
			return true
		}
	}
	return false
}

// next returns the index of the next "/*" after i, or -1.
func next(sql string, i int) int {
	if k := strings.Index(sql[i+2:], "/*"); k >= 0 {
		return i + 2 + k
	}
	return -1
}

// mariaComments turns the MariaDB executable comments /*M!NNNNNN … */ and
// /*m!…*/ into /*! … */: MariaDB runs their content, the TiDB parser skips
// them as comments and rejects 6-digit versions. The rewrite is textual, so a
// literal holding /*M! changes too; such a text is opaque (conditional).
func mariaComments(sql string) string {
	var b strings.Builder
	done := 0 // sql[:done] is in b
	for i := strings.Index(sql, "/*"); i >= 0; i = next(sql, i) {
		if rest := sql[i+2:]; strings.HasPrefix(rest, "M!") || strings.HasPrefix(rest, "m!") {
			b.WriteString(sql[done:i])
			b.WriteString("/*!")
			done = len(sql) - len(trimVersion(rest[2:]))
		}
	}
	if done == 0 {
		return sql
	}
	b.WriteString(sql[done:])
	return b.String()
}

// trimVersion drops the version of a MariaDB comment: at most 6 digits.
func trimVersion(s string) string {
	n := 0
	for n < 6 && n < len(s) && '0' <= s[n] && s[n] <= '9' {
		n++
	}
	return s[n:]
}
