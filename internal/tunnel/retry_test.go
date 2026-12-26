package tunnel

import (
	"testing"
	"time"

	"github.com/google/uuid"
)

// However often its builds failed, the next one of an organization, for which a change waits
// too, is at most 5 s away.
func TestRetryStaysNear(t *testing.T) {
	b := newBench(t, nil)
	b.instance(t, b.org, uuid.New()).connect(t, nil).next(t, 2*time.Second)
	for range 10 {
		b.hub.arm(b.org, true)
		b.hub.mu.Lock()
		b.hub.timers[b.org].Stop()
		delete(b.hub.timers, b.org)
		b.hub.mu.Unlock()
	}
	b.hub.mu.Lock()
	defer b.hub.mu.Unlock()
	if d := b.hub.backoff[b.org]; d != 5*time.Second {
		t.Fatalf("the next build comes after %v", d)
	}
}
