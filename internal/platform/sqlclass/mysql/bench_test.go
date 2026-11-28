package mysql

import (
	"strconv"
	"strings"
	"testing"
)

// BenchmarkClassifyMySQL measures new texts (the parser has no cache); it
// reports only, TestHotPathClassifyMySQL holds the budget.
func BenchmarkClassifyMySQL(b *testing.B) {
	var wide strings.Builder
	wide.WriteString("SELECT t0.a FROM t0")
	for i := 1; i <= 20; i++ {
		n := "t" + strconv.Itoa(i)
		wide.WriteString(" JOIN " + n + " ON " + n + ".id = t0.id")
	}
	for _, c := range []struct{ name, sql string }{
		{"select1", "SELECT 1"},
		{"typical", "SELECT o.id, o.total, c.name FROM orders o JOIN customers c ON c.id = o.customer_id " +
			"WHERE o.created_at >= '2026-01-01' AND c.country = 'DE' AND o.status IN ('paid', 'shipped') " +
			"ORDER BY o.created_at DESC LIMIT 50"},
		{"wide", wide.String()},
	} {
		b.Run(c.name, func(b *testing.B) {
			for b.Loop() {
				classify(c.sql)
			}
		})
	}
}
