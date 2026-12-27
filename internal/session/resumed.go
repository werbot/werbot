package session

import (
	"sync/atomic"
	"time"
)

// jobsClock is when the jobs of this process started; the zero one knows no start.
type jobsClock struct{ started atomic.Pointer[time.Time] }

// JobsStart records that the jobs of this process start now. A server that waits
// before it starts them has had no gateway connected meanwhile, so the instances
// need EndLostStartupGrace from here on. Call it before the River client starts.
func (c *jobsClock) JobsStart() {
	now := time.Now()
	c.started.Store(&now)
}

// graceOver reports whether the instances have had EndLostStartupGrace to heartbeat
// since process, the start of the process, and since JobsStart.
func (c *jobsClock) graceOver(process time.Time) bool {
	from := process
	if at := c.started.Load(); at != nil && at.After(from) {
		from = *at
	}
	return time.Since(from) >= EndLostStartupGrace
}
