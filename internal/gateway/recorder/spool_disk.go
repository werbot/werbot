package recorder

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// beginWrite returns session id, a new one starting at chunk sent, which stays until
// endWrite; s.mu is held.
func (s *Spool) beginWrite(id uuid.UUID, sent int) *session {
	ss := s.sessions[id]
	if ss == nil {
		ss = &session{sent: sent}
		s.sessions[id] = ss
	}
	ss.writing++
	return ss
}

// endWrite is the end of beginWrite; s.mu is held.
func (s *Spool) endWrite(id uuid.UUID, ss *session) {
	if ss.writing--; ss.writing == 0 && !ss.made.Load() {
		delete(s.sessions, id) // nothing of it is on the disk
	}
	s.written.Broadcast()
}

// onDisk runs write, which syncs to the disk, beside at most maxWrites-1 others.
func (s *Spool) onDisk(write func() error) error { return s.onDiskIn(context.Background(), write) }

// onDiskIn is onDisk for a write that does not begin once ctx is done: its error is that of ctx.
func (s *Spool) onDiskIn(ctx context.Context, write func() error) error {
	select {
	case s.writes <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.writes }()
	if err := ctx.Err(); err != nil { // both were ready
		return err
	}
	if s.shut.Load() {
		return errShutdown
	}
	return write()
}

// inSession is onDisk for a file of session id, whose directory it creates first.
func (s *Spool) inSession(id uuid.UUID, ss *session, write func() error) error {
	return s.onDisk(func() error {
		if !ss.made.Load() { // two first writes at once both sync it
			if err := s.mkdir(id); err != nil {
				return err
			}
			ss.made.Store(true)
		}
		return write()
	})
}

func (s *Spool) writeState(id uuid.UUID, st state) error {
	b, _ := json.Marshal(st)
	return s.write(path.Join(id.String(), stateFile), b)
}

// SaveStates writes the state.json files that Drain left behind, for the sessions not
// delivered yet. None begins after limit; it returns how many are left out. Restore does
// without them, but that of 1.3.0 loses chunks when it is stopped before all are sent.
func (s *Spool) SaveStates(limit time.Time) (left int) {
	s.mu.Lock()
	var behind []uuid.UUID
	for id, ss := range s.sessions {
		if ss.saved < ss.st.Chunks {
			behind = append(behind, id)
		}
	}
	s.mu.Unlock()
	ctx, cancel := context.WithDeadline(context.Background(), limit)
	defer cancel()
	var late atomic.Int64
	var wg sync.WaitGroup
	for _, id := range behind {
		wg.Go(func() {
			err := s.onDiskIn(ctx, func() error { return s.saveState(id) })
			if errors.Is(err, context.DeadlineExceeded) {
				late.Add(1)
			} else if err != nil {
				s.log.Warn("spool: write state", "session_id", id, "error", err)
			}
		})
	}
	wg.Wait()
	return int(late.Load())
}

// saveState writes the state.json of session id, unless it was delivered meanwhile.
func (s *Spool) saveState(id uuid.UUID) error {
	s.mu.Lock()
	ss := s.sessions[id]
	if ss == nil {
		s.mu.Unlock()
		return nil
	}
	s.beginWrite(id, ss.sent)
	st := ss.st
	s.mu.Unlock()
	err := s.writeState(id, st)
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.endWrite(id, ss)
	if err == nil {
		ss.saved = st.Chunks
	}
	s.notify() // Run may have left the directory for this write
	return err
}

// probeFile is the write Writable tries while the spool is failing.
const probeFile = ".probe"

// probeData is as large as a chunk file: an empty file still fits on a full disk.
var probeData = make([]byte, hashLen+MaxChunkRaw)

// Writable reports whether the last disk write succeeded. While it failed, each
// call first tries a chunk-sized write, so a disk with room again admits sessions.
func (s *Spool) Writable() bool {
	if !s.writeFailed.Load() {
		return true
	}
	s.probing.Lock()
	defer s.probing.Unlock()
	_ = s.onDisk(func() error {
		err := s.write(probeFile, probeData)
		if err == nil {
			_ = s.root.Remove(probeFile)
		}
		return err
	})
	return !s.writeFailed.Load()
}

// create is write for a new name: when it fails, no file is left that restore would count.
func (s *Spool) create(name string, parts ...[]byte) error {
	err := s.write(name, parts...)
	if err != nil {
		_ = s.root.Remove(name) // renamed, but its directory did not sync
	}
	return err
}

// write replaces name with parts: a synced temp file renamed over it.
func (s *Spool) write(name string, parts ...[]byte) (err error) {
	defer func() { s.writeFailed.Store(err != nil) }()
	tmp := name + tmpExt
	f, err := s.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	for _, p := range parts {
		if _, err = f.Write(p); err != nil {
			break
		}
	}
	if err == nil {
		err = s.sync(f)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = s.root.Rename(tmp, name)
	}
	if err != nil {
		_ = s.root.Remove(tmp)
		return err
	}
	return s.syncDir(path.Dir(name)) // makes the rename durable
}

// mkdir creates a session directory durably.
func (s *Spool) mkdir(id uuid.UUID) (err error) {
	defer func() { s.writeFailed.Store(err != nil) }()
	if err := s.root.MkdirAll(id.String(), 0o700); err != nil {
		return err
	}
	return s.syncDir(".")
}

func (s *Spool) syncDir(name string) error {
	d, err := s.root.Open(name)
	if err != nil {
		return err
	}
	err = s.sync(d)
	if cerr := d.Close(); err == nil {
		err = cerr
	}
	return err
}

func chunkName(id uuid.UUID, seq int) string {
	return path.Join(id.String(), fmt.Sprintf("%08d%s", seq, chunkExt))
}

func (s *Spool) readJSON(name string, v any) error {
	b, err := s.root.ReadFile(name)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

func (s *Spool) readHash(id uuid.UUID, seq int) ([]byte, error) {
	f, err := s.root.Open(chunkName(id, seq))
	if err != nil {
		return nil, err
	}
	defer f.Close() //nolint:errcheck // read only
	hash := make([]byte, hashLen)
	_, err = io.ReadFull(f, hash)
	return hash, err
}
