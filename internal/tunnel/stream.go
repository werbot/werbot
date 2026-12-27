package tunnel

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
)

// stream is one open Connect stream: a one-snapshot and a one-pool-list
// mailbox (a newer value replaces an unsent one), a queue of control messages, a mark for
// those that it missed and a close signal from the hub.
type stream struct {
	gw     Gateway
	serial string
	wake   chan struct{} // capacity 1
	done   chan struct{}
	ctl    chan ctlMsg // control messages, capacity ControlQueueSize
	missed atomic.Bool // a notification did not reach ctl: read them all from the database
	again  *time.Timer // the next read after a failed one; only the Connect loop uses it

	mu      sync.Mutex
	pending *gatewayv1.Snapshot
	pool    *gatewayv1.PoolInstances
	gen     uint64 // newest build generation offered
	err     error  // why the hub closed the stream
}

// offer puts snap in the mailbox unless a newer build was already offered.
func (s *stream) offer(snap *gatewayv1.Snapshot, gen uint64) {
	s.mu.Lock()
	if gen < s.gen {
		s.mu.Unlock()
		return
	}
	s.gen, s.pending = gen, snap
	s.mu.Unlock()
	s.signal()
}

// offerPool puts the pool list in the mailbox; the Connect loop sends it.
func (s *stream) offerPool(p *gatewayv1.PoolInstances) {
	s.mu.Lock()
	s.pool = p
	s.mu.Unlock()
	s.signal()
}

// miss makes the Connect loop send everything that the gateway may have missed (resend).
func (s *stream) miss() {
	s.missed.Store(true)
	s.signal()
}

// terminate queues terminate for the sessions ids; when they do not fit, the Connect
// loop sends all that are pending.
func (s *stream) terminate(ids []uuid.UUID) {
	for _, id := range ids {
		select {
		case s.ctl <- ctlMsg{kind: terminate, id: id, to: s}:
		default:
			s.miss()
			return
		}
	}
}

func (s *stream) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// take empties the mailbox.
func (s *stream) take() (*gatewayv1.Snapshot, *gatewayv1.PoolInstances) {
	s.mu.Lock()
	defer s.mu.Unlock()
	snap, pool := s.pending, s.pool
	s.pending, s.pool = nil, nil
	return snap, pool
}

// close ends the stream with err; the first call wins.
func (s *stream) close(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
		close(s.done)
	}
}

func (s *stream) closeErr() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.err
}
