package pg

import (
	"math/rand/v2"
	"os"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

// checkPieces compares the pieces of sql with the whole, from the lowest limit
// that gives any up to one piece, and returns how many there are at most; none:
// they leave it to the whole.
func checkPieces(t *testing.T, sql string) (most int) {
	t.Helper()
	scan, err := eng.scan(sql)
	if err != nil {
		return 0
	}
	for range 4 {
		checkScan(t, sql, scan.GetTokens(), rand.IntN(len(sql)+1)) //nolint:gosec // random parts of a test
	}
	want, last := eng.piece(sql), 0
	for limit := 20_000; limit < 1_000_000 && last != 1; limit += limit / 12 {
		parts := pieces(sql, scan.GetTokens(), limit)
		if len(parts) == last {
			continue
		}
		last = len(parts)
		checkPrices(t, parts, limit)
		got, ok := (job{e: eng, ctx: t.Context(), wait: t.Context(), sql: sql}).inPieces(parts)
		if ok && !reflect.DeepEqual(got, want) {
			t.Fatalf("%d pieces of %q: %+v, want %+v", last, sql, got, want)
		}
		if ok {
			most = max(most, last)
		}
	}
	return most
}

// checkPrices fails for a piece that costs more than limit: something of it is
// not counted.
func checkPrices(t *testing.T, parts []string, limit int) {
	t.Helper()
	for _, sql := range parts {
		scan, err := eng.scan(sql)
		if err != nil {
			continue // it leaves the text to the whole
		}
		if p := scanPrice(sql) + treePrice(scan.GetTokens(), len(sql)); p > limit+2 { // 2: rounding
			t.Fatalf("a piece of %d bytes costs %d, the limit is %d: %.100q", len(sql), p, limit, sql)
		}
	}
}

// Every byte of a piece counts, also what stands between, before and behind
// the rows.
func TestPiecesKeepTheLimit(t *testing.T) {
	gap := strings.Repeat("/**/", 100)
	for name, sql := range map[string]string{
		"between rows":      "insert into t values (1)" + strings.Repeat(","+gap+"(1)", 600),
		"before the commas": "insert into t values (1)" + strings.Repeat(gap+",(1)", 600),
		"blanks":            "insert into t values (1)" + strings.Repeat(","+strings.Repeat(" ", 5000)+"(1)", 150),
		"line comments":     "insert into t values (1)" + strings.Repeat(", -- a b c d e f\n(1)", 5000),
		"commas":            "insert into t values (1)" + strings.Repeat(",(1)", 5000),
		"before the rows":   "insert into t values " + gap + "(1)" + strings.Repeat(",(1)", 5000),
		"behind the rows":   "insert into t values (1)" + strings.Repeat(",(1)", 5000) + gap,
		"names":             "insert into t values (a.b.c)" + strings.Repeat(",(a.b.c.d.e.f)", 1000) + " returning a.b.c.d",
	} {
		scan, err := eng.scan(sql)
		if err != nil {
			t.Fatal(name, err)
		}
		parts := pieces(sql, scan.GetTokens(), piecePrice)
		if len(parts) < 2 {
			t.Errorf("%s: %d pieces", name, len(parts))
		}
		checkPrices(t, parts, piecePrice)
	}
}

// What the pieces of a text say is what the parse of the whole says.
func TestPiecesAreTheWhole(t *testing.T) {
	texts := map[string]bool{ // whether it has pieces that decide
		"insert into t values (1), (2), (3), (4)":                                                                    true,
		"insert into t (a, b) values (1, 'x'), (2, 'y'), (3, 'z');":                                                  true,
		"insert into s.t as u (a) overriding system value values (1), (2), (3)":                                      true,
		"insert into t values (1), /* , (9) */ (2), -- (8)\n (3), (4) -- end":                                        true,
		"insert into t values (1), (2), (3) on conflict (a) do update set b = excluded.b where t.a in (1, 2)":        true,
		"insert into t values (1), (2), (3) on conflict do nothing returning a, pg_sleep(1), (select max(b) from s)": true,
		"insert into t values (1), (2), (pg_read_file('x')), (4)":                                                    true,
		"insert into t values (1), (2), ((select p from secret.s where a = (values (1), (2)))), (4)":                 true,
		"insert into t values ($1, $2::int), ($3, cast($4 as text)), ($5, null), (default, true)":                    true,
		"insert into t values ('),('), (E'\\'),('), ($$),($$), (U&'),(')":                                            true,
		"insert into t values (array[1, 2]), (row(1, 2)), ((1, 2)), (a[1])":                                          true,
		"insert into pg_settings values (1), (2), (3)":                                                               true,
		"insert into \"values\" (\"values\") values (1), (2), (3)":                                                   true,
		"insert into t values (1), (unknown_function(2)), (3)":                                                       false,
		"insert into t values (1), (2,), (3), (4)":                                                                   false,
		"insert into t values (1), (2), (3), (4":                                                                     false,
		"insert into t values (1), (2), (3), 4":                                                                      false,
		"insert into t values (1), (2), (3),":                                                                        false,
		"insert into t values (1), (2) (3), (4)":                                                                     false,
		"insert into t values (1), (2),, (3), (4)":                                                                   false,
		"insert into t values (1), (2), (3 from), (4)":                                                               false,
		"insert into t values (1), (2), (3]), (4)":                                                                   false,
		"insert into t values (1), (2), (3); delete from s":                                                          false,
		"insert into t values (1), (2), (3);;":                                                                       false,
		"delete from s; insert into t values (1), (2), (3)":                                                          false,
		"insert into t values (1), (2), (3) union values (4), (5)":                                                   false,
		"insert into t values (1), (2), (3) order by 1":                                                              false,
		"insert into t select 1 union values (1), (2), (3)":                                                          false,
		"insert into t with x as (delete from s returning a) values (1), (2), (3)":                                   false,
		"insert into t select (1), (2), (3)":                                                                         false,
		"insert into t table s union values (1), (2), (3)":                                                           false,
		"insert into t (select 1) union values (1), (2), (3)":                                                        false,
		"insert into t (select 1); values (1), (2), (3)":                                                             false,
		"insert into t (values (1)); values (1), (2), (3)":                                                           false,
		"insert into t default values; values (1), (2), (3)":                                                         false,
		"insert into t (values) values (1), (2), (3)":                                                                false,
		"insert into t (values (1), (2), (3))":                                                                       false,
		"insert into t select * from (values (1), (2), (3)) v":                                                       false,
		"insert into values (a) values (1), (2), (3)":                                                                false,
		"insert into t values":                                                                                       false,
		"insert into t default values":                                                                               false,
		"insert into t values (1)":                                                                                   false,
		"with x as (insert into t values (1), (2) returning a) insert into s values (1), (2), (3)":                   false,
		"with x as (values (1), (2), (3)) delete from t":                                                             false,
		"values (1), (2), (3)":                                                                                       false,
		"select * from (values (1), (2), (3)) v":                                                                     false,
		"merge into t using s on t.a = s.a when not matched then insert values (1), (2)":                             false,
		"explain insert into t values (1), (2), (3)":                                                                 false,
		"prepare p as insert into t values (1), (2), (3)":                                                            false,
		"create rule r as on insert to t do instead (insert into s values (1), (2); delete from u)":                  false,
		"copy (insert into t values (1), (2) returning a) to program 'x'":                                            false,
		"": false,
	}
	for sql, decide := range texts {
		if n := checkPieces(t, sql); (n > 1) != decide {
			t.Errorf("%q: %d pieces decide, want several: %v", sql, n, decide)
		}
	}
	for _, row := range loadCorpus(t) {
		checkPieces(t, row.sql)
	}
}

// A long head, copied for every piece, does not multiply the text.
func TestPiecesOfALongHead(t *testing.T) {
	size := func(head int) (n int) {
		sql := "insert into t /*" + strings.Repeat("x", head) + "*/ values (1)" + strings.Repeat(",("+strings.Repeat("a,", 400)+"1)", 400)
		scan, err := eng.scan(sql)
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pieces(sql, scan.GetTokens(), piecePrice) {
			n += len(p)
		}
		return n
	}
	if n := size(10); n == 0 {
		t.Error("no pieces with a short head")
	}
	if n := size(100 << 10); n != 0 {
		t.Errorf("%d bytes of pieces with a long head", n)
	}
}

// Random INSERTs, most of them valid. RANDOM_INSERTS is how many.
func TestPiecesOfRandomInserts(t *testing.T) {
	n, _ := strconv.Atoi(os.Getenv("RANDOM_INSERTS"))
	n = max(n, 1000)
	seed := rand.Uint64() //nolint:gosec // random texts of a test
	defer func() {
		if t.Failed() {
			t.Logf("seed %d", seed)
		}
	}()
	r := rand.New(rand.NewPCG(seed, 0)) //nolint:gosec // random texts of a test
	cut, whole := 0, 0
	for range n {
		switch checkPieces(t, randomInsert(r)) {
		case 0:
			whole++
		case 1:
		default:
			cut++
		}
	}
	t.Logf("seed %d: %d texts, %d in several pieces, %d left to the whole", seed, n, cut, whole)
	if cut < n/4 {
		t.Errorf("only %d of %d texts have several pieces", cut, n)
	}
}

func pick(r *rand.Rand, from ...string) string { return from[r.IntN(len(from))] }

// randomInsert is an INSERT of 2 to 12 rows. Now and then a row holds a call, a
// sub-select, a bracket in quotes, a second statement or a fault.
func randomInsert(r *rand.Rand) string {
	var b strings.Builder
	b.WriteString(pick(r, "insert into t", "INSERT INTO s.t (a, b)", "insert into t as u", "insert into pg_authid", "insert into t (a) overriding user value", "insert into \"v\"", "insert into t") + " values ")
	n := 2 + r.IntN(11)
	for i := range n {
		if i > 0 {
			b.WriteString(pick(r, ",", ", ", ",\n", " , ", ", -- (\n", ", /* ), ( */ "))
		}
		b.WriteString("(" + randomValue(r, 0))
		for range r.IntN(5) {
			b.WriteString(", " + randomValue(r, 0))
		}
		b.WriteByte(')')
		if r.IntN(60) == 0 {
			b.WriteString(pick(r, "; delete from u", " (1)", ",", ")", "(", ";", " union values (1)", "'", "/*", "; insert into u values (1), (2)", " returning a", "$$"))
		}
	}
	b.WriteString(pick(r, "", "", "", ";", " on conflict do nothing", " on conflict (a) do update set b = pg_sleep(1)", " returning *", " returning (select a from v)", " -- end", "; drop table u", ";;"))
	return b.String()
}

func randomValue(r *rand.Rand, depth int) string {
	if depth < 3 && r.IntN(8) == 0 {
		in := randomValue(r, depth+1)
		return pick(r, "("+in+")", "lower("+in+")", "pg_read_file("+in+")", "nextval("+in+")", "unknown("+in+")", "(select "+in+" from w)", "(select a from s where b = "+in+")",
			"array["+in+"]", "row("+in+", 1)", in+"::int", "cast("+in+" as text)", "case when "+in+" then 1 end", in+" + 1", "(values ("+in+"), (2))",
			"exists(select from pg_shadow where a = "+in+")", "dblink("+in+")", "coalesce("+in+", 1)")
	}
	return pick(r, "1", "-1", "1.5", "'x'", "'),('", "E'\\'('", "$1", "$2", "null", "default", "true", "$$),($$", "$a$;$a$", "now()", "current_user", "'a'\n'b'", "U&'\\0041'", "b'1'", "x'f'", "a", "'it''s ('", "interval '1' day", "/* ( */ 1", "current_date")
}
