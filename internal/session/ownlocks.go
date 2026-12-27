package session

import (
	"sync"

	"github.com/google/uuid"
)

// ownLocksEach is how many locks in the own bucket of one organization run at once on
// a server: half of the workers of jobs.QueueRecordingsOwn, so that a slow bucket
// leaves the others to the other organizations.
const ownLocksEach = 2

// ownLocks counts the locks in own buckets that run, by organization. The zero value
// is ready to use.
type ownLocks struct {
	mu      sync.Mutex
	running map[uuid.UUID]int
}

// begin reports whether one more lock of orgID may run; end is called after it.
func (o *ownLocks) begin(orgID uuid.UUID) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.running[orgID] == ownLocksEach {
		return false
	}
	if o.running == nil {
		o.running = map[uuid.UUID]int{}
	}
	o.running[orgID]++
	return true
}

func (o *ownLocks) end(orgID uuid.UUID) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.running[orgID]--; o.running[orgID] == 0 {
		delete(o.running, orgID)
	}
}
