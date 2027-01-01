package recorder

import (
	"bytes"
	"cmp"
	"context"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/google/uuid"
)

// Run delivers the spool until ctx ends, then returns nil. Every round first sends
// the module reports in order, then the pending
// EndSession calls, so a server whose recording store is down does not hold back
// session ends; then it uploads the next chunk of each session, with the ends that
// arrive meanwhile between two chunks, and finishes the closed ones. The sessions take
// turns, because one that waits for its upload (Wait) always has more. What failed is
// retried after a doubling pause; only a server out of reach stops the others too.
//
// ponytail: one sequential uploader (about one 64 KiB chunk per round trip).
// Stage 7a drained 300 recorded sessions in 5 s (host-scaled L1); upload
// sessions in parallel if the default L1 profile (5 000 sessions at 100/s) on
// reference hardware misses the 5-minute drain.
func (s *Spool) Run(ctx context.Context) error {
	for {
		more, err := s.round(ctx)
		if ctx.Err() != nil {
			return nil
		}
		if more {
			continue
		}
		wake, retry := s.wake, (<-chan time.Time)(nil)
		if err != nil {
			s.lost()
			s.backOff(err)
			// new chunks do not cut the pause short, a new session end does: a round
			// delivers the ends first, even while the server cannot store chunks
			wake = nil
		}
		if !s.retry.IsZero() {
			retry = time.After(time.Until(s.retry))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		case <-s.ended:
			s.retry = time.Time{}
		case <-retry:
		}
	}
}

// backOff sets when what failed with err is tried again. While a session may still wait for
// it, that comes every second: what works again before uploadStalled ends no session.
func (s *Spool) backOff(err error) {
	s.pause = min(max(2*s.pause, s.opts.RetryMin), s.opts.RetryMax)
	s.mu.Lock()
	soon := s.away && time.Since(s.down) < uploadStalled
	for _, ss := range s.sessions {
		soon = soon || !ss.failing.IsZero() && !ss.gaveUp()
	}
	if soon {
		s.pause = min(s.pause, time.Second)
	}
	s.mu.Unlock()
	wait := min(jitter(s.pause), s.opts.RetryMax)
	s.retry = time.Now().Add(wait)
	s.log.Warn("spool: upload failed, retrying", "error", err, "retry_in", wait)
}

// jitter spreads d by ±20 %, so gateways do not retry in step after a server restart.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64())) //nolint:gosec // jitter, not security
}

// round sends the reports, the ends and a chunk of each session; more says that there is
// more to send. What failed before is left out until s.retry. err stops the round: the
// server is out of reach.
func (s *Spool) round(ctx context.Context) (more bool, err error) {
	due := !time.Now().Before(s.retry)
	var failed error
	if due {
		s.news() // all goes out now
		failed, err = s.sendEnds(ctx, true)
	} else {
		err = s.sendNewEnds(ctx)
	}
	if unreachable(err) {
		return false, err
	}
	failed = cmp.Or(failed, err)
	ready, failing := s.unsent()
	var slow time.Duration // lost on failures: each may take seconds, so not all at the cost of the others
	send := func(id uuid.UUID) error {
		if err := s.sendNewEnds(ctx); err != nil { // they never wait for a long recording
			return err
		}
		begun := time.Now()
		left, err := s.upload(ctx, id)
		switch {
		case err == nil:
			more = more || left
		case refused(err):
			s.reject(id, err)
		case unreachable(err) && !s.miss(id):
			return err
		default:
			s.log.Warn("spool: session upload failed", "session_id", id, "error", err)
			s.fail(id)
			failed = cmp.Or(failed, err)
			slow += time.Since(begun)
		}
		return nil
	}
	if due {
		ready = append(ready, failing...)
	}
	for _, id := range ready {
		if slow > time.Second {
			more = true
			break
		}
		if err := send(id); err != nil {
			return false, err
		}
	}
	if !due {
		return more, nil
	}
	if failed != nil {
		s.backOff(failed)
	} else {
		s.pause, s.retry = 0, time.Time{}
	}
	return more, nil
}

// unsent lists the sessions that have something to send, those that wait first, and apart
// those whose last try failed. Of these the ones that may still wait come first, the rest in
// any order: each comes first some time.
func (s *Spool) unsent() (ready, failing []uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, ss := range s.sessions {
		_, ended := s.ends[id]
		switch {
		case ss.sent == ss.st.Chunks && (!ss.closed || ended):
		case ss.missed || !ss.failing.IsZero():
			failing = append(failing, id)
		default:
			ready = append(ready, id)
		}
	}
	slices.SortFunc(ready, func(a, b uuid.UUID) int {
		return cmp.Or(falseFirst(s.sessions[a].moved == nil, s.sessions[b].moved == nil), bytes.Compare(a[:], b[:]))
	})
	slices.SortStableFunc(failing, func(a, b uuid.UUID) int {
		return falseFirst(s.sessions[a].gaveUp(), s.sessions[b].gaveUp())
	})
	return ready, failing
}

func falseFirst(a, b bool) int {
	switch {
	case a == b:
		return 0
	case b:
		return -1
	}
	return 1
}

// gaveUp reports that the upload of ss has failed for so long that it no longer waits.
func (ss *session) gaveUp() bool {
	return !ss.failing.IsZero() && time.Since(ss.failing) >= uploadStalled
}

// miss notes that a chunk of session id found no server. It reports whether that is a failure
// of this session alone: it found none before, and the chunks of others got through since.
func (s *Spool) miss(id uuid.UUID) (alone bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[id]
	alone = ss.missed && s.down.IsZero()
	ss.missed = true
	return alone
}

// fail notes that the server took no chunk of session id, but those of others. The pause may
// be a long one, of sessions that have failed for long: this one is tried again before.
func (s *Spool) fail(id uuid.UUID) {
	if soon := time.Now().Add(time.Second); s.retry.After(soon) {
		s.retry = soon
	}
	s.answered()
	s.mu.Lock()
	defer s.mu.Unlock()
	if ss := s.sessions[id]; ss != nil && ss.failing.IsZero() {
		ss.failing = time.Now()
	}
}
