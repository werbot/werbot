package recorder

import (
	"cmp"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math/rand/v2"
	"path"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
)

// errUnreadable is a spooled chunk that cannot be read back; the session moves aside.
var errUnreadable = errors.New("spool: chunk file unreadable")

// Run delivers the spool until ctx ends, then returns nil. Every pass first sends
// the module reports in order, then the pending
// EndSession calls, so a server whose recording store is down does not hold back
// session ends; then it uploads each session's chunks in order, with the ends that
// arrive meanwhile between two chunks, and finishes the closed ones. A failed pass
// is retried after a doubling pause.
//
// ponytail: one sequential uploader (about one 64 KiB chunk per round trip).
// Stage 7a drained 300 recorded sessions in 5 s (host-scaled L1); upload
// sessions in parallel if the default L1 profile (5 000 sessions at 100/s) on
// reference hardware misses the 5-minute drain.
func (s *Spool) Run(ctx context.Context) error {
	var pause time.Duration
	for {
		err := s.pass(ctx)
		if ctx.Err() != nil {
			return nil
		}
		wake, retry := s.wake, (<-chan time.Time)(nil)
		if err != nil {
			pause = min(max(2*pause, s.opts.RetryMin), s.opts.RetryMax)
			wait := min(jitter(pause), s.opts.RetryMax)
			s.log.Warn("spool: upload failed, retrying", "error", err, "retry_in", wait)
			// new chunks do not cut the pause short, a new session end does: a pass
			// delivers the ends first, even while the server cannot store chunks
			wake, retry = nil, time.After(wait)
		} else {
			pause = 0
		}
		select {
		case <-ctx.Done():
			return nil
		case <-wake:
		case <-s.ended:
		case <-retry:
		}
	}
}

// jitter spreads d by ±20 %, so gateways do not retry in step after a server restart.
func jitter(d time.Duration) time.Duration {
	return time.Duration(float64(d) * (0.8 + 0.4*rand.Float64())) //nolint:gosec // jitter, not security
}

// pass makes one delivery round and returns its first failure. It stops when the
// server is out of reach; a session that fails otherwise waits for the next pass.
func (s *Spool) pass(ctx context.Context) error {
	first, err := s.sendEnds(ctx, true)
	if err != nil {
		return err
	}
	s.mu.Lock()
	ids := sortedKeys(s.sessions)
	s.mu.Unlock()
	for _, id := range ids {
		err := s.upload(ctx, id)
		switch {
		case err == nil:
		case refused(err):
			s.reject(id, err)
		case unreachable(err):
			return err
		default:
			s.log.Warn("spool: session upload failed", "session_id", id, "error", err)
			first = cmp.Or(first, err)
		}
	}
	return first
}

// upload sends the unsent chunks of a session, then finishes a closed recording
// whose end is delivered and removes its directory. New session ends go out
// before each chunk: they never wait for a long recording.
func (s *Spool) upload(ctx context.Context, id uuid.UUID) error {
	for {
		if err := s.sendNewEnds(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		ss := s.sessions[id]
		if ss == nil {
			s.mu.Unlock()
			return nil
		}
		_, ended := s.ends[id]
		st, seq, closed := ss.st, ss.sent, ss.closed
		s.mu.Unlock()
		if seq < st.Chunks {
			if err := s.uploadChunk(ctx, id, seq); err != nil {
				return err
			}
			continue
		}
		if !closed || ended {
			return nil
		}
		return s.finish(ctx, id, st)
	}
}

// finish closes the recording of a session on the server and removes its directory.
func (s *Spool) finish(ctx context.Context, id uuid.UUID, st state) error {
	if st.Chunks > 0 {
		hash, err := hex.DecodeString(st.FinalHash)
		if err != nil {
			return fmt.Errorf("%w: final hash: %w", errUnreadable, err)
		}
		if err := s.up.FinishRecording(ctx, Manifest{SessionID: id, Chunks: st.Chunks, Bytes: st.Bytes, FinalHash: hash}); err != nil {
			return err
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeLocked(id)
	return nil
}

// uploadChunk sends chunk seq; AlreadyExists means an earlier attempt got through.
// A chunk that the state.json on the disk does not count stays there until finish:
// restore needs an unbroken row from that count on.
func (s *Spool) uploadChunk(ctx context.Context, id uuid.UUID, seq int) error {
	name := chunkName(id, seq)
	b, err := s.root.ReadFile(name)
	if err != nil {
		return fmt.Errorf("%w: %w", errUnreadable, err)
	}
	if len(b) <= hashLen {
		return fmt.Errorf("%w: %s is too short", errUnreadable, name)
	}
	if err := s.up.UploadChunk(ctx, id, seq, b[:hashLen], b[hashLen:]); err != nil && connect.CodeOf(err) != connect.CodeAlreadyExists {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	ss := s.sessions[id]
	if ss == nil {
		return nil
	}
	if seq < ss.saved {
		if err := s.root.Remove(name); err != nil {
			s.log.Warn("spool: remove uploaded chunk", "session_id", id, "seq", seq, "error", err)
		}
	}
	if ss.sent == seq {
		n := int64(len(b) - hashLen)
		ss.sent, ss.pending = seq+1, ss.pending-n
		s.addTotal(-n)
	}
	return nil
}

// endsDelivered drops the end.json of ids; a directory without a recording goes with it.
func (s *Spool) endsDelivered(ids []uuid.UUID) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, id := range ids {
		delete(s.ends, id)
		if err := s.root.Remove(path.Join(id.String(), endFile)); err != nil {
			s.log.Warn("spool: remove delivered end", "session_id", id, "error", err)
		}
		if ss := s.sessions[id]; ss == nil || !ss.stored {
			s.removeLocked(id)
		}
	}
}

// removeLocked drops a delivered session; s.mu is held. One with a write in progress
// stays and goes with a later pass.
func (s *Spool) removeLocked(id uuid.UUID) {
	ss := s.sessions[id]
	if ss != nil && ss.writing > 0 {
		return
	}
	// first what the chunks that uploadChunk left count from: a crash in the middle of
	// the removal leaves nothing to send, not a shorter recording
	_ = s.root.Remove(path.Join(id.String(), stateFile))
	_ = s.root.Remove(chunkName(id, 0))
	if err := s.root.RemoveAll(id.String()); err != nil {
		s.log.Warn("spool: remove session", "session_id", id, "error", err)
	}
	if ss != nil {
		s.addTotal(-ss.pending)
	}
	delete(s.sessions, id)
}

// reject moves a session the server refused (or that cannot be read) to
// rejected/ and stops delivering it. It waits for the writes in progress there.
func (s *Spool) reject(id uuid.UUID, cause error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rejected[id] = struct{}{} // no new chunk from here on
	for s.sessions[id] != nil && s.sessions[id].writing > 0 {
		s.written.Wait()
	}
	dst := path.Join(rejectedDir, id.String())
	if _, err := s.root.Lstat(dst); err == nil { // refused before: keep that copy too
		dst += "." + strconv.FormatInt(time.Now().UnixNano(), 10)
	}
	err := s.root.MkdirAll(rejectedDir, 0o700)
	if err == nil {
		err = s.root.Rename(id.String(), dst)
	}
	s.log.Error("spool: session refused, moved to "+rejectedDir, "session_id", id, "path", path.Join(s.root.Name(), dst), "cause", cause, "error", err)
	if ss := s.sessions[id]; ss != nil {
		s.addTotal(-ss.pending)
	}
	delete(s.sessions, id)
	delete(s.ends, id)
}

// refused reports an answer that a retry cannot change.
func refused(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeFailedPrecondition, connect.CodeInvalidArgument, connect.CodePermissionDenied, connect.CodeNotFound:
		return true
	}
	return errors.Is(err, errUnreadable)
}

// unreachable reports a failure no other session would escape: the server or the
// tunnel is down, or the pass is cancelled.
func unreachable(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return true
	}
	return false
}
