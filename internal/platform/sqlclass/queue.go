package sqlclass

import (
	"context"
	"slices"
	"sync"
)

// Queue hands out places to persons in the order they came, one to each, and
// who gives one back goes to the end. A person gets more, up to most, only
// while nobody without one waits.
type Queue struct {
	most    int
	mu      sync.Mutex
	free    int
	held    map[string]int // places by person
	waiting []*waiter
}

type waiter struct {
	person string
	alone  bool          // it gets no second place of its person
	ready  chan struct{} // closed when it has its place
}

// NewQueue returns a queue of places, at most most of them for one person.
func NewQueue(places, most int) *Queue {
	return &Queue{free: places, most: most, held: map[string]int{}}
}

func (q *Queue) take(ctx context.Context, person string, alone bool) bool {
	w := &waiter{person: person, alone: alone, ready: make(chan struct{})}
	q.mu.Lock()
	q.waiting = append(q.waiting, w)
	q.serve()
	q.mu.Unlock()
	select {
	case <-w.ready:
		return true
	case <-ctx.Done():
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	i := slices.Index(q.waiting, w)
	if i < 0 {
		return true // the place came at the same moment
	}
	q.waiting = slices.Delete(q.waiting, i, i+1)
	return false
}

// Run calls f on a place of person, for which it waits until ctx ends; false:
// it got none.
func (q *Queue) Run(ctx context.Context, person string, f func()) bool {
	return q.run(ctx, person, false, f)
}

// RunAlone is Run, but it waits as long as person has another place.
func (q *Queue) RunAlone(ctx context.Context, person string, f func()) bool {
	return q.run(ctx, person, true, f)
}

// TryAlone is RunAlone without the wait: false when no place is free for person now.
func (q *Queue) TryAlone(person string, f func()) bool {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // take still gives a free place
	if !q.take(ctx, person, true) {
		return false
	}
	defer q.give(person)
	f()
	return true
}

func (q *Queue) run(ctx context.Context, person string, alone bool, f func()) bool {
	if ctx.Err() != nil || !q.take(ctx, person, alone) {
		return false
	}
	defer q.give(person)
	f()
	return true
}

func (q *Queue) give(person string) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.free++
	if q.held[person]--; q.held[person] == 0 {
		delete(q.held, person)
	}
	slices.SortStableFunc(q.waiting, func(a, b *waiter) int { return behind(a, person) - behind(b, person) })
	q.serve()
}

// behind is 1 for a text of person, 0 for one of another.
func behind(w *waiter, person string) int {
	if w.person == person {
		return 1
	}
	return 0
}

// serve gives the free places away.
func (q *Queue) serve() {
	for q.free > 0 {
		i := q.first(1)
		if i < 0 {
			i = q.first(q.most)
		}
		if i < 0 {
			return
		}
		w := q.waiting[i]
		q.waiting = slices.Delete(q.waiting, i, i+1)
		q.free--
		q.held[w.person]++
		close(w.ready)
	}
}

// first is the first text of a person with fewer than n places, -1 without one.
func (q *Queue) first(n int) int {
	return slices.IndexFunc(q.waiting, func(w *waiter) bool { return q.held[w.person] < n && (!w.alone || q.held[w.person] == 0) })
}
