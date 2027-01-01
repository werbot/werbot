package recorder_test

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
	"github.com/werbot/werbot/internal/platform/metrics"
)

var errDisk = errors.New("input/output error")

// of reports whether f is the file or directory name of session id, a temp file too.
func of(f *os.File, id uuid.UUID, name string) bool {
	return strings.HasPrefix(f.Name(), filepath.Join(filepath.Dir(filepath.Dir(f.Name())), id.String(), name))
}

// heldSync holds the fsync that match picks until release; held is closed when one waits.
type heldSync struct {
	held, release chan struct{}
	once          sync.Once
}

func holdSync(sp *recorder.Spool, match func(*os.File) bool) *heldSync {
	h := &heldSync{held: make(chan struct{}), release: make(chan struct{})}
	sp.SetSync(func(f *os.File) error {
		if match(f) {
			h.once.Do(func() { close(h.held) })
			<-h.release
		}
		return f.Sync()
	})
	return h
}

// later runs f beside the test, which reads its error.
func later(f func() error) <-chan error {
	done := make(chan error, 1)
	go func() { done <- f() }()
	return done
}

// Different sessions sync to the disk at once, 64 at most.
func TestSpoolWritesAtOnce(t *testing.T) {
	const writers, most = 100, 64
	sp := openSpool(t, t.TempDir(), &fakeUploader{}, 0)
	var mu sync.Mutex
	now, peak := 0, 0
	count := func(d int) int {
		mu.Lock()
		defer mu.Unlock()
		now += d
		peak = max(peak, now)
		return now
	}
	full := make(chan struct{})
	var once sync.Once
	sp.SetSync(func(*os.File) error {
		n := count(1)
		defer count(-1)
		if n == most {
			once.Do(func() {
				time.Sleep(20 * time.Millisecond) // one more would come in now
				close(full)
			})
		}
		select {
		case <-full:
		case <-time.After(5 * time.Second):
		}
		return nil
	})
	var wg sync.WaitGroup
	for range writers {
		wg.Go(func() { assert.NoError(t, sp.End(uuid.New(), "closed", nil, nil)) })
	}
	wg.Wait()
	require.Equal(t, most, peak)
}

// The limits hold with 64 sessions that write at once, a third of them to a disk that
// fails: what is written counts, what failed does not.
func TestSpoolLimitWithWriters(t *testing.T) {
	const sessions, size, fit = 64, 300, 3
	reg := metrics.NewRegistry()
	sp, err := recorder.OpenSpool(t.TempDir(), &fakeUploader{}, recorder.SpoolOptions{Limit: fit*size + size - 1, Gauge: reg.Gauge("spool_bytes", "test")},
		slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	ids := make([]uuid.UUID, sessions)
	for i := range ids {
		ids[i] = numbered(i)
	}
	sp.SetSync(func(f *os.File) error {
		for i := 0; i < sessions; i += 3 {
			if of(f, ids[i], "00000001") {
				return errDisk
			}
		}
		return f.Sync()
	})
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			for seq := range fit {
				err := sp.Append(id, seq, make([]byte, 32), make([]byte, size))
				if i%3 == 0 && seq == 1 {
					assert.ErrorIs(t, err, errDisk)
					return // a recorder stops at the first error
				}
				assert.NoError(t, err)
			}
			assert.ErrorIs(t, sp.Append(id, fit, make([]byte, 32), make([]byte, size)), recorder.ErrSpoolFull)
		})
	}
	wg.Wait()
	want := int64(0)
	for i, id := range ids {
		chunks := int64(fit)
		if i%3 == 0 {
			chunks = 1
		}
		require.Equal(t, chunks*size, sp.Pending(id))
		want += chunks * size
	}
	require.Equal(t, want, sp.Total())
	rec := httptest.NewRecorder()
	reg.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	require.Contains(t, rec.Body.String(), fmt.Sprintf("spool_bytes %d\n", want))
}

// A chunk counts from before it is on the disk, so that writes at once see each other.
func TestSpoolCountsChunkBeingWritten(t *testing.T) {
	sp := openSpool(t, t.TempDir(), &fakeUploader{}, 0)
	id := uuid.New()
	h := holdSync(sp, func(f *os.File) bool { return of(f, id, "00000000") })
	done := later(func() error { return sp.Append(id, 0, make([]byte, 32), make([]byte, 100)) })
	<-h.held
	require.EqualValues(t, 100, sp.Pending(id))
	require.EqualValues(t, 100, sp.Total())
	close(h.release)
	require.NoError(t, <-done)
	require.EqualValues(t, 100, sp.Total())
}

// Two first writes of a session at once: none is confirmed before the directory is on
// the disk.
func TestSpoolFirstWritesAtOnce(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, &fakeUploader{}, 0)
	id := uuid.New()
	h := holdSync(sp, func(f *os.File) bool { return filepath.Clean(f.Name()) == dir })
	chunk := later(func() error { return sp.Append(id, 0, make([]byte, 32), []byte("gz")) })
	<-h.held
	end := later(func() error { return sp.End(id, "closed", nil, nil) })
	select {
	case <-end:
		t.Fatal("confirmed in a directory that a crash can take away")
	case <-time.After(20 * time.Millisecond):
	}
	close(h.release)
	require.NoError(t, <-chunk)
	require.NoError(t, <-end)
}

// An fsync that fails, of a file or of its directory, fails that write alone: nothing
// of it is confirmed, sent or found after a restart, and other sessions go on.
func TestSpoolFailedSync(t *testing.T) {
	for name, fails := range map[string]func(f *os.File, id uuid.UUID) bool{
		"file":      func(f *os.File, id uuid.UUID) bool { return of(f, id, "0") || of(f, id, "end") },
		"directory": func(f *os.File, id uuid.UUID) bool { return filepath.Base(f.Name()) == id.String() },
	} {
		t.Run(name, func(t *testing.T) {
			dir, up := t.TempDir(), newStrictServer()
			sp := openSpool(t, dir, up, 0)
			bad, good := numbered(1), numbered(2)
			require.NoError(t, sp.Append(bad, 0, make([]byte, 32), []byte("first")))
			sp.SetSync(func(f *os.File) error {
				if fails(f, bad) {
					return errDisk
				}
				return f.Sync()
			})
			require.ErrorIs(t, sp.Append(bad, 1, make([]byte, 32), []byte("lost")), errDisk)
			require.ErrorIs(t, sp.End(bad, "closed", nil, nil), errDisk)
			require.NoFileExists(t, filepath.Join(dir, bad.String(), "00000001.chunk"))
			require.NoFileExists(t, filepath.Join(dir, bad.String(), "end.json"))
			require.Empty(t, sp.PendingEnds())
			require.EqualValues(t, len("first"), sp.Total())
			require.True(t, sp.Writable(), "the disk is well by now")

			require.NoError(t, sp.Append(good, 0, make([]byte, 32), []byte("other")))
			require.NoError(t, sp.End(good, "closed", nil, nil))
			require.NoError(t, sp.Shutdown())
			next := openSpool(t, dir, up, 0)
			require.NoError(t, next.Pass(t.Context()))
			require.Equal(t, map[uuid.UUID][]string{bad: {"first"}, good: {"other"}}, up.chunks)
			require.Equal(t, map[uuid.UUID]string{good: "closed"}, up.ends)
		})
	}
}

// The end of a session goes out while its first chunk is still being written: the
// directory stays, and the chunk follows.
func TestSpoolEndDeliveredDuringFirstChunk(t *testing.T) {
	dir, up := t.TempDir(), &fakeUploader{}
	sp := openSpool(t, dir, up, 0)
	id := uuid.New()
	h := holdSync(sp, func(f *os.File) bool { return of(f, id, "00000000") })
	runSpool(t, sp)
	done := later(func() error { return sp.Append(id, 0, make([]byte, 32), []byte("gz")) })
	<-h.held
	require.NoError(t, sp.End(id, "closed", nil, nil))
	require.Eventually(t, func() bool { return len(sp.PendingEnds()) == 0 }, 5*time.Second, time.Millisecond)
	require.DirExists(t, filepath.Join(dir, id.String()))
	close(h.release)
	require.NoError(t, <-done)
	require.NoError(t, sp.Close(id))
	want := []string{fmt.Sprintf("end %s closed", id), fmt.Sprintf("chunk %s 0", id), fmt.Sprintf("finish %s 1", id)}
	require.Eventually(t, func() bool { return len(up.journal()) == len(want) }, 5*time.Second, time.Millisecond)
	require.Equal(t, want, up.journal())
	require.Eventually(t, gone(filepath.Join(dir, id.String())), 5*time.Second, time.Millisecond)
}

// A session that the server refuses while a chunk of it is being written moves aside
// whole. That chunk fails, and the disk does not count as broken.
func TestSpoolRejectedDuringWrite(t *testing.T) {
	dir, up := t.TempDir(), &fakeUploader{}
	up.code.Store(uint32(connect.CodeFailedPrecondition))
	const limit = 1000
	sp := openSpool(t, dir, up, limit)
	id := uuid.New()
	_, _ = appendN(t, sp, id, 1)
	h := holdSync(sp, func(f *os.File) bool { return of(f, id, "00000001") })
	write := later(func() error { return sp.Append(id, 1, make([]byte, 32), []byte("gz")) })
	<-h.held
	pass := later(func() error { return sp.Pass(t.Context()) })
	require.Eventually(t, func() bool { // the refusal comes before the check of the size
		return !errors.Is(sp.Append(id, 2, make([]byte, 32), make([]byte, limit+1)), recorder.ErrSpoolFull)
	}, 5*time.Second, time.Millisecond, "no new chunk during the wait")
	close(h.release)
	require.Error(t, <-write)
	require.NoError(t, <-pass)
	require.NoDirExists(t, filepath.Join(dir, id.String()))
	require.FileExists(t, filepath.Join(dir, "rejected", id.String(), "00000001.chunk"))
	require.Zero(t, sp.Total())
	sp.SetSync(func(*os.File) error { return errDisk })
	require.True(t, sp.Writable(), "nothing to try")
}

// Close during a write of the same session counts: the recording is finished.
func TestSpoolClosedDuringWrite(t *testing.T) {
	up := &fakeUploader{}
	sp := openSpool(t, t.TempDir(), up, 0)
	id := uuid.New()
	h := holdSync(sp, func(f *os.File) bool { return of(f, id, "00000000") })
	done := later(func() error { return sp.Append(id, 0, make([]byte, 32), []byte("gz")) })
	<-h.held
	require.NoError(t, sp.Close(id))
	close(h.release)
	require.NoError(t, <-done)
	require.NoError(t, sp.Pass(t.Context()))
	require.Equal(t, []string{fmt.Sprintf("chunk %s 0", id), fmt.Sprintf("finish %s 1", id)}, up.journal())
}

// Questions for room at once do not disturb each other: a disk that is well again takes
// new sessions.
func TestSpoolWritableAtOnce(t *testing.T) {
	sp := openSpool(t, t.TempDir(), &fakeUploader{}, 0)
	sp.SetSync(func(*os.File) error { return errDisk })
	require.Error(t, sp.End(uuid.New(), "closed", nil, nil))
	sp.SetSync((*os.File).Sync)
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() { assert.True(t, sp.Writable()) })
	}
	wg.Wait()
}

// Reports written at once, some to a disk that fails: each confirmed one has its own file
// and is there after a restart.
func TestSpoolReportsAtOnce(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, &fakeUploader{}, 0)
	var syncs, confirmed atomic.Int32
	sp.SetSync(func(f *os.File) error {
		if syncs.Add(1)%7 == 0 {
			return errDisk
		}
		return f.Sync()
	})
	var wg sync.WaitGroup
	for i := range 200 {
		wg.Go(func() {
			if sp.Report("m", []byte(fmt.Sprint(i))) == nil {
				confirmed.Add(1)
			}
		})
	}
	wg.Wait()
	total := sp.Total()
	require.NoError(t, sp.Shutdown())
	files, err := filepath.Glob(filepath.Join(dir, "reports", "*.json"))
	require.NoError(t, err)
	require.Len(t, files, int(confirmed.Load()))
	require.Equal(t, total, openSpool(t, dir, &fakeUploader{}, 0).Total())
}

// Shutdown waits for the writes in progress and lets no other one begin: what was
// confirmed is all that the next Spool in the directory finds.
func TestSpoolShutdownDuringWrites(t *testing.T) {
	dir := t.TempDir()
	sp := openSpool(t, dir, &fakeUploader{}, 0)
	h := holdSync(sp, func(f *os.File) bool { return filepath.Base(f.Name()) == "end.json.tmp" })
	var confirmed atomic.Int64
	var wg sync.WaitGroup
	for range 100 {
		wg.Go(func() {
			if sp.End(uuid.New(), "closed", nil, nil) == nil {
				confirmed.Add(1)
			}
		})
	}
	<-h.held
	down := later(sp.Shutdown)
	require.Eventually(t, func() bool { return sp.Close(uuid.New()) != nil }, 5*time.Second, time.Millisecond, "no write begins any more")
	select {
	case <-down:
		t.Fatal("the directory is given up with a write in progress")
	case <-time.After(20 * time.Millisecond):
	}
	close(h.release)
	require.NoError(t, <-down)
	next := openSpool(t, dir, &fakeUploader{}, 0)
	found := len(next.PendingEnds())
	wg.Wait()
	require.EqualValues(t, confirmed.Load(), found)
	require.Positive(t, found)
	require.Less(t, found, 100)
}
