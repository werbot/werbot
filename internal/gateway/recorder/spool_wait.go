package recorder

import (
	"time"

	"github.com/google/uuid"
)

// uploadStalled is how long a session waits while the upload makes no progress. A call that
// gets no answer ends after 10 s; this leaves time to try again.
const uploadStalled = 15 * time.Second

// Wait holds up a session that writes faster than the server takes its recording. It
// returns once the unsent rest is below the mark. It also returns when the upload of all has
// made no progress for uploadStalled (stalledSince), or this session has failed that long: the
// session may then write on up to the limit, without another wait until a chunk gets through. done, Drain,
// Shutdown and a refusal end it at once. It holds no lock and no place of a write.
func (s *Spool) Wait(id uuid.UUID, done <-chan struct{}) {
	for {
		moved, left := s.mustWait(id)
		if left <= 0 {
			return
		}
		select {
		case <-moved:
		case <-time.After(left):
		case <-done:
			return
		case <-s.noWait:
			return
		}
	}
}

// mustWait returns how long session id waits at most from now on, and what ends when it
// has to look again before that.
func (s *Spool) mustWait(id uuid.UUID) (moved <-chan struct{}, left time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[id]
	if ss == nil || ss.pending <= s.markLocked() {
		return nil, 0
	}
	last := s.stalledSince(ss.since)
	if !ss.failing.IsZero() && ss.failing.Before(last) {
		last = ss.failing
	}
	if ss.moved == nil {
		ss.moved = make(chan struct{})
	}
	return ss.moved, time.Until(last.Add(uploadStalled))
}

// stalledSince is since when the upload makes no progress: from the last answer of the server,
// but not from before since. Ends and reports are answers too, many of them can keep the
// chunks back. They do not count once a call found no server: while only the recording store
// is down, ends still go through. s.mu is held.
func (s *Spool) stalledSince(since time.Time) time.Time {
	last := s.answer
	if !s.down.IsZero() && s.down.Before(last) {
		last = s.down
	}
	if last.Before(since) {
		last = since
	}
	return last
}

// markLocked is the unsent rest from which on a session waits; s.mu is held. It leaves room
// below the limit for what comes without a wait: the buffer, typed input, the last part.
// While the server answers it is no more than the room left in the spool: sessions that
// wait share it and leave as much free as each of them has, so new ones still get in.
func (s *Spool) markLocked() int64 {
	spare := s.opts.Limit / 64
	mark := s.opts.Limit - spare
	if !s.away {
		mark = max(min(mark, s.opts.Max-s.Total()), spare)
	}
	return mark
}

// answered notes that the server took a call.
func (s *Spool) answered() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answer, s.away = time.Now(), false
}

// lost notes that the server is out of reach.
func (s *Spool) lost() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.away = true
	if s.down.IsZero() {
		s.down = time.Now()
	}
	for _, ss := range s.sessions {
		ss.look()
	}
}

// look makes a session that waits look again; the lock of the spool is held.
func (ss *session) look() {
	if ss.moved != nil {
		close(ss.moved)
		ss.moved = nil
	}
}
