package kubeproxy

import (
	"net"
	"sync"
	"sync/atomic"

	"github.com/moby/spdystream"

	"github.com/werbot/werbot/internal/gateway"
)

// Bounds of the data that waits in the gateway because the other side of its command
// does not read it. Each side of a command, the client and the cluster, has its own
// count: with one for both, an output nobody reads would stop the input of the same
// command. Only SPDY queues: a WebSocket and a port-forward pass in fixed pieces.
//
// 2 * maxHeld wait for a command at most, so 32 MiB for the maxStreams of a session, and
// maxHeldOver and 2 * freeHeld for each command in the process. A side that has no room
// is read no further, which loses nothing: it goes on when its data is read, and ends as
// any command that is idle. This is what waits; the connections of a command take more.
const (
	maxHeld     = 512 << 10 // of one side: 15 frames of kubectl or containerd
	freeHeld    = 160 << 10 // of one side, whatever the others hold: a piece fits, so each command goes on
	maxHeldOver = 128 << 20 // of all sides of the process together, over freeHeld of each; less with a small GOMEMLIMIT (memoryOf)
	maxPiece    = 128 << 10 // a longer frame comes in pieces

	// frameCost is what a frame takes beside its data, here and in the package. A
	// terminal and a copy of small files send many short ones.
	frameCost = 256

	_ uint = freeHeld - frameCost - maxPiece // not below 0
)

// heldOver is what all commands of the process hold over freeHeld. It is one for the
// process and not one for a connector or a session, for so is the memory.
var heldOver = &budget{limit: queueMemory}

// budget is a number of bytes for many to take from.
type budget struct {
	limit int64
	used  atomic.Int64
	watch heldWatch
}

// take takes n, or nothing when less is left.
func (b *budget) take(n int64) bool {
	for {
		used := b.used.Load()
		if used+n > b.limit {
			return false
		}
		if b.used.CompareAndSwap(used, used+n) {
			b.watch.add(n)
			return true
		}
	}
}

func (b *budget) give(n int64) {
	b.used.Add(-n)
	b.watch.add(-n)
}

// share is the data one side of a command sent and the other did not read yet. A frame is
// counted before there is room made for it (take) and given back with its last byte (give)
// or at the end of the command (drop).
type share struct {
	over   *budget
	closed chan struct{} // of the connection
	freed  chan struct{} // takes a value when something was given back

	mu      sync.Mutex
	of      *gateway.Resource // nil: not known
	held    int64
	waiting map[uint32][][]byte // the frames of each stream
	dropped bool
}

func newShare(closed chan struct{}) *share {
	return &share{over: heldOver, closed: closed, freed: make(chan struct{}, 1), waiting: map[uint32][][]byte{}}
}

// take counts a frame with n bytes of data. It waits while the command holds all it may,
// or the gateway does, so that the sender has to wait too. What another command gives
// back wakes nobody: this one goes on once its own data is read. An error comes when the
// connection is closed. Only the reader of the connection calls it.
func (s *share) take(n int64) error {
	for {
		ok, short := s.try(n)
		if ok {
			return nil
		}
		if short {
			s.over.short()
		}
		select {
		case <-s.freed:
		case <-s.closed:
			return net.ErrClosed
		}
	}
}

// try is take without the wait; short tells that the gateway has nothing left.
func (s *share) try(n int64) (ok, short bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n += frameCost
	if s.dropped || s.held+n > maxHeld {
		return false, false
	}
	was := overFree(s.held)
	more := overFree(s.held+n) - was
	if more > 0 && !s.over.take(more) {
		return false, true
	}
	if s.held += n; was == 0 && more > 0 {
		s.over.watch.join(s)
	}
	return true, false
}

// belongs names the resource of the command.
func (s *share) belongs(of *gateway.Resource) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.of = of
}

// keep adds a frame that was taken to those of the stream id.
func (s *share) keep(id uint32, frame []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.dropped {
		s.waiting[id] = append(s.waiting[id], frame)
	}
}

// next is the next frame of the stream id, nil after drop. It is held until give.
func (s *share) next(id uint32) (frame []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if q := s.waiting[id]; len(q) > 0 {
		frame, q[0] = q[0], nil
		s.waiting[id] = q[1:]
	}
	return frame
}

// give gives back a frame with n bytes of data, or what is left of it after drop.
func (s *share) give(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.release(min(int64(n)+frameCost, s.held))
	select {
	case s.freed <- struct{}{}:
	default:
	}
}

// drop gives everything back at the end of the command, after which nothing is taken.
func (s *share) drop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.release(s.held)
	s.dropped, s.waiting = true, nil
}

func (s *share) release(n int64) {
	was := overFree(s.held)
	if s.held -= n; was > 0 {
		s.over.give(was - overFree(s.held))
		if overFree(s.held) == 0 {
			s.over.watch.leave(s)
		}
	}
}

func overFree(n int64) int64 { return max(0, n-freeHeld) }

// heldFrames reads the data of a stream from held. The stream has a byte for each frame
// (spdyFrames.read).
type heldFrames struct {
	s    *spdystream.Stream
	held *share
	size int    // of the current frame
	rest []byte // of it
}

func (f *heldFrames) Read(p []byte) (int, error) {
	if len(f.rest) == 0 {
		if _, err := f.s.ReadData(); err != nil {
			return 0, err
		}
		if f.rest = f.held.next(f.s.Identifier()); f.rest == nil {
			return 0, net.ErrClosed
		}
		f.size = len(f.rest)
	}
	n := copy(p, f.rest)
	if f.rest = f.rest[n:]; len(f.rest) == 0 {
		f.rest = nil // free, now that it is given back
		f.held.give(f.size)
	}
	return n, nil
}
