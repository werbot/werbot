package pg

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	raw "github.com/wasilibs/go-pgquery/parser"
)

// costlyKinds are the kinds of texts, a piece repeated between a head and a
// tail, that took the fast form longest for their price in a search over the
// words and statements of the grammar.
var costlyKinds = [][3]string{
	{"select 1", ",1", ""}, {"select 1", ",1.5", ""}, {"select 1", ",'a'", ""}, {"select 1", ",$1", ""},
	{"select 1", ",b'1'", ""}, {"select 1", ",(1)", ""}, {"select 1", ",a", ""}, {"select 1", ",a.b", ""},
	{"select 1", ",date'1'", ""}, {"select 1", ",current_date", ""}, {"select 1", "+1", ""},
	{"drop function f(char", ",char", ")"}, {"drop function f(char", ",bit", ")"}, {"drop function f(char", ",json", ")"},
	{"drop function f", ",g(char)", ""}, {"drop function f(", strings.Repeat("v", 1<<16) + ",bit", "bit)"},
	{"set a", ".a", "=1"}, {"grant select on a", ".a", " to b"}, {"select 1", ";drop table a", ""},
	{"select 1", "/**/", ""}, {"select 1", "+", "1"}, {"select 1", "- ", "1"}, {"select ", "(", "1"}, {"select a", "[1]", ""},
	{"select '", "/*+-", "'"}, {"copy t from stdin", " csv", ""}, {"values(1)", ",(1)", ""},
	{"set a", "." + strings.Repeat("a", 60), "=1"},
	{"do ''", " ''", ""}, {"select 1; do u&''", " u&''", ""},
}

// isFast reports whether sql gets the fast form for scan and parse.
func isFast(tb testing.TB, sql string) bool {
	tb.Helper()
	price := scanPrice(sql)
	if price > maxScanPrice {
		return false
	}
	s, err := eng.scan(sql)
	return err != nil || price+treePrice(s.GetTokens(), len(sql)) <= maxPrice
}

// fastTimes are the shortest of n times the fast form needs for each of
// texts, taken in turn: a busy host slows them alike.
func fastTimes(n int, texts ...string) []time.Duration {
	out := make([]time.Duration, len(texts))
	for i := range n {
		for k, sql := range texts {
			start := time.Now()
			if _, err := raw.ScanToProtobuf(sql); err == nil {
				_, _ = raw.ParseToProtobuf(sql)
			}
			if d := time.Since(start); i == 0 || d < out[k] {
				out[k] = d
			}
		}
	}
	return out
}

// query is an ordinary query of about size bytes.
func query(size int) string {
	var b strings.Builder
	b.WriteString("select u.id, u.name, count(o.id) from users u join orders o on o.user_id = u.id where u.id = 7")
	for n := 0; b.Len() < size-40; n++ {
		fmt.Fprintf(&b, " and (o.status_%d = 'open' or o.total > 100)", n)
	}
	return b.String() + " group by u.id"
}

// The dearest texts the price lets into the fast form take it at most as long
// as an ordinary query of 40 KB: 60 ms on a server without other work.
func TestFastFormTime(t *testing.T) {
	for _, k := range costlyKinds {
		text := func(n int) string { return k[0] + strings.Repeat(k[1], n) + k[2] }
		n := sort.Search((1<<20)/len(k[1]), func(n int) bool { return !isFast(t, text(n+1)) })
		d := fastTimes(4, text(n), query(40<<10))
		if d[0] > d[1] {
			d = fastTimes(30, text(n), query(40<<10))
		}
		if d[0] > d[1] {
			t.Errorf("%.20s %.20q*%d %s: %v, an ordinary query of 40 KB %v", k[0], k[1], n, k[2], d[0], d[1])
		}
	}
}

// Constants without a comma are options of a statement, dearer than those of a
// list.
func TestConstantsWithoutCommas(t *testing.T) {
	for _, c := range []string{" ''", " u&''"} {
		sql := "do ''" + strings.Repeat(c, 1000)
		scan, err := eng.scan(sql)
		if err != nil {
			t.Fatal(err)
		}
		if p := treePrice(scan.GetTokens(), len(sql)); p < 1000*priceName {
			t.Errorf("1000 of %s cost %d", c, p)
		}
	}
}

func TestOrdinaryTextsAreFast(t *testing.T) {
	for name, sql := range map[string]string{
		"query": query(10 << 10), "rows": rows(300), "literal": "insert into t values ('" + strings.Repeat("some words, ", 5000) + "')",
	} {
		if !isFast(t, sql) {
			t.Errorf("%s of %d bytes is dear", name, len(sql))
		}
	}
	for _, row := range loadCorpus(t) {
		if !isFast(t, row.sql) {
			t.Errorf("corpus line %d is dear", row.line)
		}
	}
}

// rows is an INSERT of n ordinary rows of about 90 bytes.
func rows(n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = "(" + strconv.Itoa(100_000+i) + ",'Example Name','user@example.com','2026-12-27 10:11:12','a short note of a row')"
	}
	return "insert into t (id, name, mail, created, note) values " + strings.Join(out, ",\n")
}
