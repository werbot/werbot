package session_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/session"
)

// answerAfter is how long a delayedStore takes for each chunk.
const answerAfter = 20 * time.Millisecond

// delayedStore answers each Get after answerAfter, and one that is given up only
// after as long again. It counts the reads until their body is closed.
type delayedStore struct {
	session.RecordingStore
	answer func(seq int) (io.ReadCloser, error) // both nil: the chunk that is stored
	silent int                                  // from this chunk on it never answers; 0: it always does

	mu               sync.Mutex
	open, most, last int // reads that run now, the most at once, the last chunk asked for
}

func (s *delayedStore) count(n, seq int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open += n
	s.most, s.last = max(s.most, s.open), max(s.last, seq)
}

func (s *delayedStore) reads() (open, most, last int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.open, s.most, s.last
}

func (s *delayedStore) Get(ctx context.Context, org, sid uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	s.count(1, seq)
	rc, err := s.get(ctx, org, sid, seq, version)
	if err != nil {
		s.count(-1, seq)
		return nil, err
	}
	return countedBody{rc, func() { s.count(-1, seq) }}, nil
}

func (s *delayedStore) get(ctx context.Context, org, sid uuid.UUID, seq int, version string) (io.ReadCloser, error) {
	answered := time.After(answerAfter)
	if s.silent > 0 && seq >= s.silent {
		answered = nil
	}
	select {
	case <-answered:
	case <-ctx.Done():
		time.Sleep(answerAfter)
		return nil, ctx.Err()
	}
	if s.answer != nil {
		if rc, err := s.answer(seq); rc != nil || err != nil {
			return rc, err
		}
	}
	return s.RecordingStore.Get(ctx, org, sid, seq, version)
}

type countedBody struct {
	io.ReadCloser
	closed func()
}

func (b countedBody) Close() error {
	defer b.closed()
	return b.ReadCloser.Close()
}

// keeps finishes the recording of e with n chunks and returns them.
func (e recEnv) keeps(t *testing.T, n int) (want []string) {
	t.Helper()
	gz, hashes := makeChunks(t, n)
	e.ingestAll(t, gz, hashes)
	require.NoError(t, e.finish(t, n, sumLen(gz), hashes[n-1]))
	for _, chunk := range gz {
		want = append(want, string(chunk))
	}
	return want
}

// delayed puts a delayedStore before the store of e.
func (e recEnv) delayed() *delayedStore {
	s := &delayedStore{RecordingStore: e.store.RecordingStore}
	e.store.RecordingStore = s
	return s
}

// readTimes is how long the recording of e takes when its chunks are read one by
// one, as Verify does, and with Chunks, which must give want.
func (e recEnv) readTimes(t *testing.T, want []string) (oneByOne, ahead time.Duration) {
	t.Helper()
	began := time.Now()
	require.True(t, e.verify(t).Verified)
	oneByOne, began = time.Since(began), time.Now()
	got, err := e.chunks(t, e.f.OrgID)
	ahead = time.Since(began)
	require.NoError(t, err)
	assert.Equal(t, want, got)
	return oneByOne, ahead
}

// TestChunksReadAhead: Chunks reads 8 chunks at once and passes them on in order.
// A receiver that is slow holds it: no more than the next 8 are read. Verify and
// replay read one after another.
func TestChunksReadAhead(t *testing.T) {
	e := newRecEnv(t)
	want := e.keeps(t, 40)
	s := e.delayed()
	require.True(t, e.verify(t).Verified)
	_, most, _ := s.reads()
	assert.Equal(t, 1, most, "Verify")

	oneByOne, ahead := e.readTimes(t, want)
	t.Logf("%d chunks, an answer after %s: one by one %s, Chunks %s", len(want), answerAfter, oneByOne, ahead)
	assert.Less(t, ahead, oneByOne/2)
	open, most, _ := s.reads()
	assert.Equal(t, 8, most)
	assert.Zero(t, open)

	s = e.delayed()
	require.NoError(t, e.rec.Chunks(t.Context(), e.f.OrgID, e.sid, func(seq int, _ []byte) error {
		if seq%10 == 0 {
			time.Sleep(3 * answerAfter)
		}
		_, _, last := s.reads()
		assert.LessOrEqual(t, last, seq+8)
		return nil
	}))
}

// TestChunksFirstErrorInOrder: a chunk that cannot be read ends Chunks with its own
// error after all chunks before it, also when a later one failed first in another
// way, and nothing is read any more.
func TestChunksFirstErrorInOrder(t *testing.T) {
	e := newRecEnv(t)
	want := e.keeps(t, 30)
	fails := map[string]struct {
		is     error
		code   string
		answer func() (io.ReadCloser, error)
	}{
		"missing": {fs.ErrNotExist, "", func() (io.ReadCloser, error) { return nil, fmt.Errorf("chunk: %w", fs.ErrNotExist) }},
		"damaged": {session.ErrChunkDamaged, "", func() (io.ReadCloser, error) { return io.NopCloser(strings.NewReader("damaged")), nil }},
		"refused": {apperr.ErrUnavailable, "AccessDenied", func() (io.ReadCloser, error) { return nil, refusal{} }},
		"cut off": {apperr.ErrUnavailable, "", func() (io.ReadCloser, error) {
			return io.NopCloser(iotest.ErrReader(errors.New("connection reset"))), nil
		}},
	}
	stored := e.store.RecordingStore
	for name, first := range fails {
		for laterName, later := range fails {
			if name == laterName {
				continue
			}
			t.Run(name+" before "+laterName, func(t *testing.T) {
				e.store.RecordingStore = stored
				s := e.delayed()
				s.answer = func(seq int) (io.ReadCloser, error) {
					switch seq {
					case 5:
						time.Sleep(3 * answerAfter) // the others have their answers before
						return first.answer()
					case 6, 9:
						return later.answer()
					}
					return nil, nil
				}
				got, err := e.chunks(t, e.f.OrgID)
				open, _, last := s.reads()
				assert.Zero(t, open)
				assert.LessOrEqual(t, last, 5+7)
				assert.Equal(t, want[:5], got)
				for _, is := range []error{fs.ErrNotExist, session.ErrChunkDamaged, apperr.ErrUnavailable, session.ErrChain} {
					assert.Equal(t, is == first.is, errors.Is(err, is), "%v: %v", is, err) //nolint:errorlint // compares the sentinels
				}
				if answer, ok := errors.AsType[interface {
					error
					ErrorCode() string
				}](err); ok {
					assert.Equal(t, first.code, answer.ErrorCode())
				} else {
					assert.NotErrorIs(t, err, apperr.ErrUnavailable, "has a code")
				}
			})
		}
	}
	e.store.RecordingStore = stored
	got, err := e.chunks(t, e.f.OrgID)
	require.NoError(t, err, "control")
	assert.Equal(t, want, got)
}

// TestChunksLeavesNoRead: whatever ends Chunks in the middle, no read runs and no
// body is open when it has returned. It waits for no answer then.
func TestChunksLeavesNoRead(t *testing.T) {
	e := newRecEnv(t)
	want := e.keeps(t, 30)
	s := e.delayed()
	s.silent = 6
	stop := errors.New("disk full")
	for name, c := range map[string]struct {
		is error
		at func(cancel context.CancelFunc) error // what the receiver does at chunk 3
	}{
		"receiver fails":  {stop, func(context.CancelFunc) error { return stop }},
		"caller leaves":   {apperr.ErrUnavailable, func(cancel context.CancelFunc) error { cancel(); return nil }},
		"receiver panics": {nil, func(context.CancelFunc) error { panic("receiver") }},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			got, began := 0, time.Now()
			run := func() error {
				return e.rec.Chunks(ctx, e.f.OrgID, e.sid, func(seq int, gz []byte) error {
					assert.Equal(t, want[seq], string(gz))
					got++
					if seq == 3 {
						return c.at(cancel)
					}
					return nil
				})
			}
			if c.is == nil {
				assert.PanicsWithValue(t, "receiver", func() { _ = run() })
			} else {
				require.ErrorIs(t, run(), c.is)
			}
			open, _, _ := s.reads()
			assert.Zero(t, open)
			assert.LessOrEqual(t, got, s.silent, "at most what was read before")
			assert.Less(t, time.Since(began), 30*time.Second)
		})
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*answerAfter)
	defer cancel()
	require.Error(t, e.rec.Chunks(ctx, e.f.OrgID, e.sid, func(int, []byte) error { return nil }), "the time of the caller is over")
	open, _, _ := s.reads()
	assert.Zero(t, open)
}

// TestChunksReadAheadOwnBucket: each read of an own bucket has the limit of one
// request, not all of them together.
func TestChunksReadAheadOwnBucket(t *testing.T) {
	a, _, p, _, _ := twoBuckets(t)
	want := a.keeps(t, 20)
	p.deadline = nil
	_, ahead := a.readTimes(t, want)
	require.Less(t, ahead, 5*time.Second)
	assert.Len(t, p.deadline, 2*len(want), "Verify and Chunks")
	assert.NotContains(t, p.deadline, false)
}
