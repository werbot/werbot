package sqlclass

import (
	"context"
	"math"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// taken gives the Turns places for the test, for a person as many as there are, as in Turns.
func taken(t *testing.T, places int) {
	t.Helper()
	old := Turns
	Turns = NewQueue(places, math.MaxInt)
	t.Cleanup(func() { Turns = old })
}

var longest, long = strings.Repeat("a", longText), strings.Repeat("a", longText+1)

// A text up to longText never waits; a longer one waits for a place until WaitLimit or the
// end of its context.
func TestCheckLongWaitsWithLongTextsOnly(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		taken(t, 0)
		ran := false
		if start := time.Now(); !CheckLong(t.Context(), "a", longest, func() { ran = true }) || !ran || time.Since(start) != 0 {
			t.Error("a short text waited")
		}
		start := time.Now()
		if CheckLong(t.Context(), "a", long, func() { t.Error("checked without a place") }) || time.Since(start) != WaitLimit {
			t.Errorf("gave up after %v", time.Since(start))
		}
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start = time.Now()
		if CheckLong(ctx, "a", long, func() { t.Error("checked without a place") }) || time.Since(start) != time.Second {
			t.Errorf("waited %v for a caller who left", time.Since(start))
		}
	})
}

// One person has one long text checked at a time, however many places are free, and another
// person has the next one.
func TestCheckLongIsOneAPerson(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		taken(t, 2)
		start := time.Now()
		var a, b []time.Duration // when the checks of each were over
		check := func(person string, over *[]time.Duration) {
			CheckLong(t.Context(), person, long, func() { time.Sleep(time.Second); *over = append(*over, time.Since(start)) })
		}
		for range 5 {
			go check("a", &a)
		}
		synctest.Wait()
		go check("b", &b)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if len(a) != 5 || a[4] != 5*time.Second {
			t.Errorf("the texts of a: %v", a)
		}
		if len(b) != 1 || b[0] != time.Second {
			t.Errorf("the text of b: %v", b)
		}
	})
}

// A check that panics gives its place back.
func TestCheckLongAfterPanic(t *testing.T) {
	taken(t, 1)
	func() {
		defer func() { _ = recover() }()
		CheckLong(t.Context(), "a", long, func() { panic("parser") })
	}()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if !CheckLong(ctx, "a", long, func() {}) {
		t.Error("the place is lost")
	}
}

// TryLong checks one long text of a person at a time and never waits.
func TestTryLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		taken(t, 2)
		start, checked := time.Now(), 0
		try := func(person, text string) bool { return TryLong(person, text, func() { checked++ }) }
		if !try("a", long) || checked != 1 {
			t.Error("a free place is not taken")
		}
		if !TryLong("a", long, func() {
			for range 64 {
				if try("a", long) {
					t.Error("a second long text of a")
				}
			}
			if !try("a", "ls") || !try("b", long) {
				t.Error("a short text, or the free place for b")
			}
		}) || !try("a", long) {
			t.Error("the place is lost")
		}
		if checked != 4 || time.Since(start) != 0 {
			t.Errorf("%d checks in %v", checked, time.Since(start))
		}
	})
}
