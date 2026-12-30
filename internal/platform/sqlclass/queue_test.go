package sqlclass

import (
	"context"
	"testing"
	"testing/synctest"
	"time"
)

// The places go to those who have none, in the order they came, and only then
// to those who have one, if they may have more. Who gives one back goes to the
// end.
func TestQueueIsFair(t *testing.T) {
	for _, c := range []struct {
		places, most int
		want         string
	}{{1, 1, "abcabaa"}, {2, 2, "aabcaba"}, {2, 1, "abcabaa"}} {
		synctest.Test(t, func(t *testing.T) {
			q := NewQueue(c.places, c.most)
			got := make(chan string, 7)
			for _, p := range []string{"a", "a", "a", "a", "b", "c", "b"} {
				go func() {
					q.take(t.Context(), p, false)
					got <- p
				}()
				synctest.Wait()
			}
			order := ""
			for range cap(got) {
				p := <-got
				order += p
				q.give(p)
				synctest.Wait()
			}
			if order != c.want {
				t.Errorf("%d places, %d a person: order %s, want %s", c.places, c.most, order, c.want)
			}
			if q.free != c.places || len(q.held) != 0 || len(q.waiting) != 0 {
				t.Errorf("left behind: %d free, held %v, %d waiting", q.free, q.held, len(q.waiting))
			}
		})
	}
}

// Who stops waiting gets no place, and a panic gives its place back.
func TestQueueGivesUp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewQueue(1, 1)
		done := make(chan struct{})
		go q.Run(t.Context(), "a", func() { <-done })
		synctest.Wait()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		start := time.Now()
		if q.Run(ctx, "b", func() { t.Error("it ran") }) || time.Since(start) != time.Second {
			t.Errorf("no refusal after a second, but after %v", time.Since(start))
		}
		close(done)
		synctest.Wait()
		func() {
			defer func() { _ = recover() }()
			q.Run(t.Context(), "c", func() { panic("x") })
		}()
		if !q.Run(t.Context(), "d", func() {}) || q.free != 1 || len(q.waiting) != 0 {
			t.Error("the place is not free")
		}
	})
}

// A text that is to run alone waits for the other place of its person, though
// the queue would give that person more.
func TestQueueRunsAlone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		q := NewQueue(3, 3)
		q.Run(t.Context(), "a", func() {
			ctx, cancel := context.WithTimeout(t.Context(), time.Second)
			defer cancel()
			if q.RunAlone(ctx, "a", func() {}) || !q.RunAlone(t.Context(), "b", func() {}) || !q.Run(t.Context(), "a", func() {}) {
				t.Error("want no place for a alone, one for b alone and a second one for a")
			}
		})
		if !q.RunAlone(t.Context(), "a", func() {}) {
			t.Error("no place for a alone after its other text")
		}
	})
}
