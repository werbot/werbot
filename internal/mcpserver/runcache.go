package mcpserver

import (
	"context"
	"sync"
	"time"

	"github.com/google/uuid"
)

// runCache holds one value per agent run for ttl.
type runCache[T any] struct {
	ttl  time.Duration
	mu   sync.Mutex
	runs map[uuid.UUID]cached[T]
}

type cached[T any] struct {
	at time.Time
	v  T
}

func newRunCache[T any](ttl time.Duration) *runCache[T] {
	return &runCache[T]{ttl: ttl, runs: map[uuid.UUID]cached[T]{}}
}

// get is the value of the run of ctx: cached, else (fresh, missing or older
// than ttl) from fetch. The lock is not held while fetch runs: runs do not
// wait for each other.
func (c *runCache[T]) get(ctx context.Context, fresh bool, fetch func(context.Context) (T, error)) (T, error) {
	var zero T
	run, err := mustRun(ctx)
	if err != nil {
		return zero, err
	}
	c.mu.Lock()
	e, ok := c.runs[run]
	c.mu.Unlock()
	if !fresh && ok && time.Since(e.at) < c.ttl {
		return e.v, nil
	}
	v, err := fetch(ctx)
	if err != nil {
		return zero, err
	}
	c.store(run, v)
	return v, nil
}

// store keeps v for run and drops the values that expired.
// ponytail: O(runs) sweep per store; a heap when a replica holds many runs at once.
func (c *runCache[T]) store(run uuid.UUID, v T) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id, e := range c.runs {
		if time.Since(e.at) >= c.ttl {
			delete(c.runs, id)
		}
	}
	c.runs[run] = cached[T]{at: time.Now(), v: v}
}
