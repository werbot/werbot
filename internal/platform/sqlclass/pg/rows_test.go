package pg

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"

	pgq "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"
)

func sameTokens(a, b tokens) bool {
	return slices.EqualFunc(a, b, func(a, b *pgq.ScanToken) bool {
		return a.GetStart() == b.GetStart() && a.GetEnd() == b.GetEnd() && a.GetToken() == b.GetToken() && a.GetKeywordKind() == b.GetKeywordKind()
	})
}

// checkScan compares the scan of sql in parts of about size bytes with all,
// the scan of the whole, and returns whether it could be cut.
func checkScan(t *testing.T, sql string, all tokens, size int) bool {
	t.Helper()
	got, err := (job{e: eng, ctx: t.Context(), wait: t.Context(), sql: sql}).scanRows(size, math.MaxInt)
	if err == nil && !sameTokens(got, all) {
		t.Fatalf("%q in parts of %d bytes: other tokens", sql, size)
	}
	return err == nil && size < len(sql)
}

// Wherever a text is cut, inside whatever token: the rows its scan shows
// before that are rows of the whole.
func TestRowsBeforeAnyCut(t *testing.T) {
	for _, value := range []string{
		`'it''s'`, "'two\nlines'", `E'a\'b'`, `E'\\'`, `U&'\0041' uescape '!'`, "'one'\n  'two'", "'one' -- c\n 'two'",
		`$tag$ '),(' $$ $tag$`, `$$),($$`, `/* a /* ),( */ b */ 1`, "1 -- ),(\n", `"a "" ),("`, `1e5`, `1.5e-10`, `0x1F`, `1_000`,
		`'(1),(2)'`, `'),('`, `'é, 漢字 ),( 😀'`, `é`, `$1`, `b'01'`, `n'x'`, `a::int`, `a <= b`, `a <@ b`, `a ->> 'b'`, `1 - -1`, `2 / 3 * 4`, `+ + 1`, `.5`, `(1, (2), 3)`, `array[(1), (2)]`, `(select (1), (2))`,
	} {
		for _, tail := range []string{"", " on conflict (a) do update set b = (1), c = (2)", " returning (a), (b)", "; delete from t where a in ((1), (2))"} {
			sql := "insert into t (a, b) values (1, " + value + ")" + strings.Repeat(", ("+value+")", 6) + tail
			all, err := eng.tokens(sql)
			if err != nil {
				t.Fatalf("%q: %v", sql, err)
			}
			rows, cut := 0, false
			for n := range len(sql) {
				cut = checkScan(t, sql, all, n) || cut
				part, err := eng.tokens(sql[:n])
				if err != nil {
					continue
				}
				k := lastRow(part)
				if rows = max(rows, k); !sameTokens(part[:k], all[:k]) {
					t.Fatalf("%q cut at %d: other tokens", sql, n)
				}
			}
			if rows == 0 {
				t.Errorf("%q: no cut shows a row", sql)
			}
			if !cut {
				t.Errorf("%q: no scan in parts", sql)
			}
		}
	}
}

// A text without rows, or with a fault, is not scanned in parts.
func TestNoRowsNoParts(t *testing.T) {
	for _, sql := range []string{
		"select 1, 2, 3, 4, 5, 6", "insert into t values ('" + strings.Repeat("),(", 100) + "')", "insert into t values (1), (2), (3), ('", "f((1), (2), (3), (4), (5), (6))", "insert into t values (1) (2) (3)",
	} {
		for n := range len(sql) {
			if got, err := (job{e: eng, ctx: t.Context(), wait: t.Context(), sql: sql}).scanRows(n, math.MaxInt); err == nil {
				t.Errorf("%.40q in parts of %d bytes: %d tokens", sql, n, len(got))
			}
		}
	}
}

// Large INSERTs of ordinary rows need no place of the stoppable form: they
// keep their class while one person has the only one and four more wait.
func TestRowsNeedNoDearPlace(t *testing.T) {
	withPlaces(t, 1, dearLimit)
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	dearPlaces.Run(ctx, "a", func() {
		for i := range 4 {
			wg.Go(func() { of(ctx, "bcde"[i:i+1], endless(i)) })
		}
		for _, n := range []int{2200, 11_000} {
			if r := of(ctx, "z", rows(n)); r.Transient || slices.Contains(r.Classes, opaque) || !slices.Equal(r.WriteTables, []string{"public.t"}) {
				t.Errorf("%d rows: %v %v, transient %v", n, r.Classes, r.WriteTables, r.Transient)
			}
		}
	})
}

// The end of its context ends a scan between two parts.
func TestContextEndsAScan(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	scans := 0
	withEngine(t, &engine{parse: eng.parse, scan: func(sql string) (*pgq.ScanResult, error) {
		scans++
		cancel()
		return pgquery.Scan(sql)
	}})
	eng.ready.Store(true)
	if r := of(ctx, "a", rows(11_000)); !isTransientOpaque(r) || scans != 1 {
		t.Errorf("%v, transient %v, %d scans", r.Classes, r.Transient, scans)
	}
}
