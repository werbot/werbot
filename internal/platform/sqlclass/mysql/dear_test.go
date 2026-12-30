package mysql

import (
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"

	"github.com/werbot/werbot/internal/platform/shellclass"
	"github.com/werbot/werbot/internal/platform/sqlclass"
)

func of(ctx context.Context, sql string) sqlclass.Result {
	return sqlclass.Classify(sqlclass.MySQL, sql, sqlclass.Options{Person: "a", Context: ctx})
}

// inserted is an ordinary INSERT of n bytes, which is a multiple of 4.
func inserted(n int) string { return repeated("insert into t values (1)", ",(1)", n-24) }

const ordinaryRow = ",(12345,'Example Name','user@example.com','2026-12-27 10:11:12','a short note of a row')"

// waits reports whether the person of of gets no place at once.
func waits(t *testing.T) bool {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	return !sqlclass.DearPlaces.Run(ctx, "a", func() {})
}

// tables is a text of n bytes, an even number, that costs more than rows.
func tables(n int) string { return repeated("select 1 from ab", ",a", n-16) }

// A text over a length or a price waits for the one place of its person, which
// a text of any dialect may hold, and is transient without it; a short one
// never waits, and a long one of few tokens needs a turn only.
func TestLongTextTakesThePlaceOfItsPerson(t *testing.T) {
	for _, c := range []struct {
		place         func(context.Context, string, func()) bool
		waits, passes string
	}{
		{sqlclass.Turns.RunAlone, inserted(turnText + 4), inserted(turnText)},
		{sqlclass.Turns.RunAlone, inserted(dearText + 4), inserted(turnText)},
		{sqlclass.DearPlaces.Run, tables(4 * dearText), joins(500) + repeated(" join (a", ",a", 20_000) + ")"}, // dear, but short
		{sqlclass.DearPlaces.Run, repeated("select 1 from a /*M!", ",a", 4*dearText) + "*/", inserted(dearText)},
		{sqlclass.DearPlaces.Run, inserted(maxPrice + 100), inserted(maxPrice - 100)},
	} {
		c.place(t.Context(), "a", func() {
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			start := time.Now()
			assert.True(t, of(ctx, c.waits).Transient)
			assert.Less(t, time.Since(start), sqlclass.WaitLimit/2) // the session ended first
			assert.False(t, of(t.Context(), c.passes).Transient)
		})
		assert.False(t, of(t.Context(), c.waits).Transient)
		assert.False(t, Parser{}.Classify(c.waits, sqlclass.Options{}).Transient) // no context
	}
}

// An ordinary INSERT keeps its class while other persons have all places of
// the texts that take long.
func TestInsertNeedsNoDearPlace(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	for _, person := range []string{"b", "c", "d", "e"} {
		wg.Go(func() { sqlclass.DearPlaces.Run(ctx, person, func() { <-ctx.Done() }) })
	}
	assert.Eventually(t, func() bool { return waits(t) }, time.Minute, time.Millisecond)
	for _, size := range []int{10_000, 64 << 10, sqlclass.MaxText - 100} {
		soon, stop := context.WithTimeout(ctx, 2*time.Second)
		defer stop()
		assert.Equal(t, []shellclass.Class{shellclass.Write}, of(soon, repeated("insert into t values (1)", ordinaryRow, size)).Classes, size)
	}
}

// The parser cannot be stopped: a text whose session ends while it is parsed
// holds its place until then. On a busy host a parse may end before the test
// sees it, so it has more than one try.
func TestDearTextHoldsItsPlaceToTheEnd(t *testing.T) {
	sql := repeated("select 1 from a", ",a", mostPrice/2-100) // the parser takes long for it
	start := time.Now()
	of(t.Context(), sql)
	alone := time.Since(start)
	var waited []time.Duration
	for range 5 {
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan sqlclass.Result, 1)
		go func() { done <- of(ctx, sql) }()
		for len(done) == 0 {
			if waits(t) {
				break
			}
		}
		cancel()
		start = time.Now()
		sqlclass.DearPlaces.Run(t.Context(), "a", func() { waited = append(waited, time.Since(start)) })
		<-done
		if slices.Max(waited) > alone/4 {
			return
		}
	}
	t.Errorf("the place is free %v after the end of the session, a parse takes %v", waited, alone)
}

// A dear text has given its turn back when it waits for its place: a few that
// wait would stop everybody else's.
func TestDearTextWaitsWithoutATurn(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()
	sqlclass.DearPlaces.Run(ctx, "a", func() {
		wg.Go(func() { of(ctx, tables(4*dearText)) })
		time.Sleep(100 * time.Millisecond) // its price is counted now
		soon, stop := context.WithTimeout(ctx, sqlclass.WaitLimit/2)
		defer stop()
		assert.True(t, sqlclass.Turns.RunAlone(soon, "a", func() {}))
	})
}

// The lexer calls itself for every comment: what stack that takes does not
// stay with the goroutine of the session.
func TestStackGoesWithTheText(t *testing.T) {
	stack := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.StackInuse
	}
	before := stack()
	sql := strings.Repeat("/*!", 250_000) + "select 1"
	assert.NotEmpty(t, of(t.Context(), sql).Classes)
	assert.Less(t, stack(), before+16<<20)
	assert.False(t, within(sql, maxPrice)) // here, and before the lexer goes through them
	assert.Less(t, stack(), before+16<<20)
}

// What the parser made of a long text goes with the text: a pooled parser
// would keep it past the next GC, while the next text has its place.
func TestLongTextLeavesNothingInThePool(t *testing.T) {
	heap := func() uint64 {
		var m runtime.MemStats
		runtime.GC()
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	sql := repeated("select a", ",a", 200_000) // 50 MiB in the parser
	before := heap()
	assert.Equal(t, cRead, of(t.Context(), sql).Classes)
	assert.Less(t, heap(), before+8<<20)
	runtime.KeepAlive(sql)
}

// What runs apart is waited for, and a panic in it ends neither the process
// nor the place.
func TestApart(t *testing.T) {
	ended := false
	assert.True(t, sqlclass.DearPlaces.Run(t.Context(), "a", apart(func() {
		time.Sleep(20 * time.Millisecond)
		ended = true
		panic("x")
	})))
	assert.True(t, ended)
	assert.False(t, waits(t))
}
