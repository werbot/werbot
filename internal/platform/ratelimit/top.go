package ratelimit

import (
	"cmp"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// topN is how many organizations Top names.
	topN = 10
	// topWindow is the time in which Top counts.
	topWindow = 5 * time.Minute
)

// Top finds the organizations with the most requests.
type Top struct {
	mu    sync.Mutex
	start time.Time // of the window that runs
	count map[uuid.UUID]int64
	last  map[string]int64 // of the window before, never changed
}

// NewTop returns a Top whose first window begins now.
func NewTop() *Top { return &Top{start: time.Now(), count: map[uuid.UUID]int64{}} }

// Add counts one request of org.
func (t *Top) Add(org uuid.UUID) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rotate()
	t.count[org]++
}

// Snapshot returns the requests in the last window that has ended, of the topN organizations
// with the most, by their id.
func (t *Top) Snapshot() map[string]int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rotate()
	return t.last
}

// rotate ends the windows that are over. The caller holds t.mu.
func (t *Top) rotate() {
	over := time.Since(t.start) / topWindow
	if over < 1 {
		return
	}
	t.last = nil // nobody asked for anything in the last of several windows
	if over == 1 {
		t.last = most(t.count)
	}
	clear(t.count)
	t.start = t.start.Add(over * topWindow)
}

// most returns the topN largest counts; of equal ones the smaller id comes first.
func most(count map[uuid.UUID]int64) map[string]int64 {
	orgs := slices.SortedFunc(maps.Keys(count), func(a, b uuid.UUID) int {
		return cmp.Or(cmp.Compare(count[b], count[a]), slices.Compare(a[:], b[:]))
	})
	top := map[string]int64{}
	for _, org := range orgs[:min(len(orgs), topN)] {
		top[org.String()] = count[org]
	}
	return top
}
