package recorder

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"strconv"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
)

// errUnreadable is a spooled chunk that cannot be read back; the session moves aside.
var errUnreadable = errors.New("spool: chunk file unreadable")

// upload sends the next chunk of a session; more says that it is worth another call. Without
// one it finishes a closed recording whose end is delivered and removes its directory.
func (s *Spool) upload(ctx context.Context, id uuid.UUID) (more bool, err error) {
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil {
		s.mu.Unlock()
		return false, nil
	}
	_, ended := s.ends[id]
	st, seq, closed := ss.st, ss.sent, ss.closed
	s.mu.Unlock()
	switch {
	case seq < st.Chunks:
		return true, s.uploadChunk(ctx, id, seq)
	case !closed || ended:
		return false, nil
	}
	return false, s.finish(ctx, id, st)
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
		s.answered()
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
	s.answered()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down = time.Time{}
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
		ss.failing, ss.missed = time.Time{}, false
		ss.look()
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
// stays and goes with a later round.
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
		ss.look()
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
// tunnel is down, or the round is cancelled.
func unreachable(err error) bool {
	switch connect.CodeOf(err) {
	case connect.CodeUnavailable, connect.CodeDeadlineExceeded, connect.CodeCanceled:
		return true
	}
	return false
}
