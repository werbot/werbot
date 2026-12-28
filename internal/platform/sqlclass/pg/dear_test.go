package pg

import (
	"context"
	"math"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pgq "github.com/pganalyze/pg_query_go/v6"
	pgquery "github.com/wasilibs/go-pgquery"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

// withPlaces gives the stoppable form n places, and a text limit in it, for the
// test. Nothing waits in vain because the server is busy.
func withPlaces(t *testing.T, n int, limit time.Duration) {
	t.Helper()
	places, old, wait := dearPlaces, dearLimit, waitLimit
	dearPlaces, dearLimit, waitLimit = newQueue(n, places.most), limit, time.Minute
	t.Cleanup(func() { dearPlaces, dearLimit, waitLimit = places, old, wait })
}

// endless takes both forms far longer than dearLimit.
func endless(i int) string {
	return "select " + strconv.Itoa(i) + strings.Repeat("+", 64_000) + "1"
}

func of(ctx context.Context, person, sql string) sqlclass.Result {
	return sqlclass.Classify(sqlclass.Postgres, sql, sqlclass.Options{Person: person, Context: ctx})
}

func isOpaque(r sqlclass.Result) bool {
	return !r.Transient && slices.Equal(r.Classes, []shellclass.Class{opaque})
}

// A text that takes too long is opaque after dearLimit. It breaks nothing, and
// the collector does not wait for it.
func TestTooDearIsOpaque(t *testing.T) {
	withPlaces(t, 1, 2*time.Second)
	of(t.Context(), "a", endless(0)[:2000]) // compiles the form
	done := make(chan sqlclass.Result, 1)
	start := time.Now()
	go func() { done <- of(t.Context(), "a", endless(1)) }()
	time.Sleep(100 * time.Millisecond)
	collect := time.Now()
	runtime.GC()
	if d := time.Since(collect); d > time.Second {
		t.Errorf("a collection took %v", d)
	}
	r := <-done
	if d := time.Since(start); !isOpaque(r) || d < dearLimit || d > 5*dearLimit {
		t.Errorf("%v, transient %v, after %v", r.Classes, r.Transient, d)
	}
	if Broken() || !slices.Equal(classify("select 1").Classes, []shellclass.Class{read}) {
		t.Error("the parser is broken")
	}
	if r := of(t.Context(), "a", "select 1"+strings.Repeat("/**/", 500)); !slices.Equal(r.Classes, []shellclass.Class{read}) {
		t.Errorf("the next text: %v", r.Classes)
	}
}

// A text that needs too much memory is opaque; the parser goes on.
func TestTooLargeIsOpaque(t *testing.T) {
	if r := of(t.Context(), "a", "set a"+strings.Repeat(".a", 500_000)+" = 1"); !isOpaque(r) || Broken() {
		t.Errorf("%v, transient %v, broken %v", r.Classes, r.Transient, Broken())
	}
}

// The end of its context ends a text that runs and one that waits for its
// place, and neither result is kept.
func TestContextEndsACostlyText(t *testing.T) {
	withPlaces(t, 1, dearLimit)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan sqlclass.Result, 2)
	for i := range 2 {
		go func() { done <- of(ctx, "a", endless(i)) }()
	}
	time.Sleep(200 * time.Millisecond)
	cancel()
	start := time.Now()
	for range 2 {
		if r := <-done; !isTransientOpaque(r) {
			t.Errorf("%v, transient %v", r.Classes, r.Transient)
		}
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("the end took %v", d)
	}
	if r := of(ctx, "a", rows(3000)); !isTransientOpaque(r) {
		t.Errorf("a text after the end: %v, transient %v", r.Classes, r.Transient)
	}
}

// A text that gets no place within waitLimit is transient.
func TestCostlyTextWaitsForAPlace(t *testing.T) {
	withPlaces(t, 1, dearLimit)
	waitLimit = 300 * time.Millisecond
	dearPlaces.run(t.Context(), "a", func() {
		start := time.Now()
		if r := of(t.Context(), "b", endless(0)); !isTransientOpaque(r) || time.Since(start) < waitLimit {
			t.Errorf("%v, transient %v, after %v", r.Classes, r.Transient, time.Since(start))
		}
	})
}

// While one person has every place, and more texts wait, the large INSERT of
// another keeps its class, also when there is one place only.
func TestCostlyTextsLeaveOthersTheirClass(t *testing.T) {
	for _, places := range []int{1, 2} {
		t.Run(strconv.Itoa(places), func(t *testing.T) {
			withPlaces(t, places, 3*time.Second)
			ctx, cancel := context.WithCancel(t.Context())
			var wg sync.WaitGroup
			defer wg.Wait()
			defer cancel()
			for i := range 8 {
				wg.Go(func() { of(ctx, "a", endless(i)) })
			}
			time.Sleep(200 * time.Millisecond)
			if places > 1 { // one person does not get them all
				soon, stop := context.WithTimeout(ctx, time.Second)
				defer stop()
				if !dearPlaces.run(soon, "b", func() {}) {
					t.Error("no place is left for another person")
				}
			}
			for _, sql := range []string{rows(11_000), rows(200), "select 1" + strings.Repeat(",a", 2600)} {
				if r := of(ctx, "b", sql); r.Transient || slices.Contains(r.Classes, opaque) {
					t.Errorf("%.20q, %d bytes: %v, transient %v", sql, len(sql), r.Classes, r.Transient)
				}
			}
		})
	}
}

// Every way to classify a text gives one result.
func TestAllFormsAgree(t *testing.T) {
	for _, row := range loadCorpus(t) {
		j := job{e: eng, ctx: t.Context(), wait: t.Context(), sql: row.sql}
		want := eng.piece(row.sql)
		if got := j.stoppable(j.parsed); !reflect.DeepEqual(got, want) {
			t.Errorf("corpus line %d: %+v, want %+v", row.line, got, want)
		}
	}
	for name, sql := range map[string]string{
		"pieces": rows(800), "pieces after a dear scan": rows(3000), "a tail": rows(800) + " returning pg_sleep(1)",
		"an unknown call in the last row": rows(800) + ",(unknown(1), 1, 1, 1, 1)", "a fault in the last row": rows(800) + ",(1", "a dear tree": "select 1" + strings.Repeat(",a", 5000),
		"too many operators": "insert into t values (1" + strings.Repeat("),(-1", 2100) + ")", "too many after a scan in parts": rows(3000) + strings.Repeat(",(-1,1,1,1,1)", 2100),
		"too many after a dear scan": "select 1" + strings.Repeat("/**/", 1000) + strings.Repeat("+1", 2100),
	} {
		scan, err := eng.scan(sql)
		want := sqlclass.Opaque()
		if err == nil && !tooDeep(scan) {
			want = eng.piece(sql)
		}
		if got := of(t.Context(), "a", sql); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v %v %v, want %v %v %v", name, got.Classes, got.Tables, got.WriteTables, want.Classes, want.Tables, want.WriteTables)
		}
	}
}

// A piece that breaks the parser leaves no result, like any other text.
func TestPieceThatTrapsIsTransient(t *testing.T) {
	withEngine(t, &engine{scan: pgquery.Scan, parse: func(string) (*pgq.ParseResult, error) { panic("wasm trap") }})
	eng.ready.Store(true)
	if r := of(t.Context(), "a", rows(800)); !isTransientOpaque(r) {
		t.Errorf("%v, transient %v", r.Classes, r.Transient)
	}
}

// The scanner of the fast form does not get a text that is dear to scan, nor
// its parser one with a dear tree.
func TestFastFormGetsNoDearText(t *testing.T) {
	var scans, parses, dear atomic.Int32
	withEngine(t, &engine{
		scan: func(sql string) (*pgq.ScanResult, error) {
			scans.Add(1)
			if scanPrice(sql) > maxScanPrice {
				dear.Add(1)
			}
			return pgquery.Scan(sql)
		},
		parse: func(sql string) (*pgq.ParseResult, error) { parses.Add(1); return pgquery.Parse(sql) },
	})
	eng.ready.Store(true)
	of(t.Context(), "a", "select 1"+strings.Repeat("/**/", 1000))
	if n := scans.Load(); n != 0 {
		t.Errorf("%d scans of a run of comments", n)
	}
	// Its first rows are dearer to scan than the average says.
	of(t.Context(), "a", "insert into t values "+strings.Repeat("(1,2,3,4,5,6,7,8),", 8000)+strings.Repeat("('"+strings.Repeat("x", 1000)+"'),", 500)+"(1)")
	if n := scans.Swap(0); n < 5 || dear.Load() != 0 || parses.Swap(0) < 2 {
		t.Errorf("%d scans of a large INSERT, %d of them dear", n, dear.Load())
	}
	of(t.Context(), "a", "select 1"+strings.Repeat(",a", 5000))
	if s, p := scans.Load(), parses.Load(); s != 1 || p != 0 {
		t.Errorf("%d scans and %d parses of a dear tree, want 1 and 0", s, p)
	}
}

func TestDearCount(t *testing.T) {
	for _, c := range []struct {
		limit int64
		cpus  int
		want  int
	}{
		{math.MaxInt64, 8, 2}, {math.MaxInt64, 1, 1}, {math.MaxInt64, 3, 1},
		{920 << 20, 8, 1}, {2 << 30, 8, 2}, {4 << 30, 8, 4}, {64 << 30, 64, 4}, {64 << 30, 4, 2}, {100 << 20, 8, 1},
	} {
		if got := dearCount(c.limit, c.cpus); got != c.want {
			t.Errorf("limit %d MiB, %d CPUs: %d places, want %d", c.limit>>20, c.cpus, got, c.want)
		}
	}
}
