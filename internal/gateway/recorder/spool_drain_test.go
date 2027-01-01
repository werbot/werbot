package recorder_test

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
)

// During a stop a chunk costs the fsync of its file and of its directory, no more.
func TestSpoolDrainWritesChunksOnly(t *testing.T) {
	sp := openSpool(t, t.TempDir(), &fakeUploader{}, 0)
	id := uuid.New()
	_, _ = appendN(t, sp, id, 1)
	var syncs atomic.Int32
	sp.SetSync(func(*os.File) error { syncs.Add(1); return nil })
	require.NoError(t, sp.Append(id, 1, make([]byte, 32), []byte("gz")))
	require.EqualValues(t, 4, syncs.Swap(0), "ordinary work: state.json too")
	sp.Drain()
	require.NoError(t, sp.Append(id, 2, make([]byte, 32), []byte("gz")))
	require.EqualValues(t, 2, syncs.Load())
}

// What a stop takes for progress of the disk: a chunk, an end, nothing that failed.
func TestSpoolLastWrite(t *testing.T) {
	sp := openSpool(t, t.TempDir(), &fakeUploader{}, 0)
	id, last := uuid.New(), sp.LastWrite()
	require.Zero(t, last)
	require.NoError(t, sp.Append(id, 0, make([]byte, 32), []byte("gz")))
	require.True(t, sp.LastWrite().After(last))
	last = sp.LastWrite()
	require.NoError(t, sp.End(id, "closed", nil, nil))
	require.True(t, sp.LastWrite().After(last))
	last = sp.LastWrite()
	sp.SetSync(func(*os.File) error { return errDisk })
	require.Error(t, sp.Append(id, 1, make([]byte, 32), []byte("gz")))
	require.Error(t, sp.End(uuid.New(), "closed", nil, nil))
	require.Equal(t, last, sp.LastWrite())
}

// The states that a stop left behind are current after SaveStates, except for what is
// delivered by then or when no time is left.
func TestSpoolSaveStates(t *testing.T) {
	const sessions = 100
	dir, up := t.TempDir(), newStrictServer()
	sp := openSpool(t, dir, up, 0)
	sp.Drain()
	for i := range sessions {
		_, _ = appendN(t, sp, numbered(i), 3)
	}
	sent := numbered(sessions)
	_, _ = appendN(t, sp, sent, 1)
	require.NoError(t, sp.Close(sent))
	require.NoError(t, sp.Pass(t.Context()))
	_, _ = appendN(t, sp, numbered(sessions+1), 1)

	require.Equal(t, sessions+1, sp.SaveStates(time.Now()), "no time left")
	states := func() []string {
		list, err := filepath.Glob(filepath.Join(dir, "*", "state.json"))
		require.NoError(t, err)
		return list
	}
	require.Empty(t, states())
	require.Zero(t, sp.SaveStates(time.Now().Add(time.Minute)))
	require.Len(t, states(), sessions+1)
	require.NoError(t, sp.Shutdown())
	b, err := fs.ReadFile(os.DirFS(dir), numbered(0).String()+"/state.json")
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"chunks":3,"bytes":303,"final_hash":%q}`, strings.Repeat("03", 32)), string(b))

	next := openSpool(t, dir, up, 0)
	require.NoError(t, next.Pass(t.Context()))
	for i := range sessions + 2 {
		require.True(t, up.finished[numbered(i)], i)
	}
	require.NoDirExists(t, filepath.Join(dir, "rejected"))
}

// SaveStates does not queue behind the writers once its time is over, before or while it waits.
func TestSpoolSaveStatesBehindWriters(t *testing.T) {
	const sessions, writers = 100, 64
	synctest.Test(t, func(t *testing.T) {
		sp := openSpool(t, t.TempDir(), &fakeUploader{}, 0)
		sp.Drain()
		for i := range sessions {
			_, _ = appendN(t, sp, numbered(i), 1)
		}
		disk := holdSync(sp, func(*os.File) bool { return true })
		var writes []<-chan error
		for i := range writers {
			writes = append(writes, later(func() error { return sp.Append(numbered(i), 1, make([]byte, 32), []byte("gz")) }))
		}
		synctest.Wait()
		for _, limit := range []time.Duration{0, 5 * time.Second} {
			start := time.Now()
			left := make(chan int, 1)
			go func() { left <- sp.SaveStates(start.Add(limit)) }()
			select {
			case n := <-left:
				require.Equal(t, sessions, n)
				require.Equal(t, limit, time.Since(start))
			case <-time.After(time.Minute):
				close(disk.release)
				<-left
				t.Fatal("SaveStates waits for the writers")
			}
		}
		close(disk.release)
		for _, w := range writes {
			require.NoError(t, <-w)
		}
		require.Zero(t, sp.SaveStates(time.Now().Add(time.Minute)))
		require.NoError(t, sp.Shutdown())
	})
}

// A stop leaves the chunks that state.json does not count, also those already sent: the
// next start finds an unbroken row and sends the rest. Sent ones do not use up the limit.
func TestSpoolRestoresAfterDrain(t *testing.T) {
	const size = 100
	for _, before := range []int{0, 2} { // chunks from before the stop
		dir, id, up := t.TempDir(), uuid.New(), newStrictServer()
		sp := openSpool(t, dir, up, 2*size)
		seq := 0
		add := func(n int) {
			for range n {
				require.NoError(t, sp.Append(id, seq, make([]byte, 32), make([]byte, size)))
				seq++
			}
		}
		files := func() []string {
			list, err := filepath.Glob(filepath.Join(dir, id.String(), "*.chunk"))
			require.NoError(t, err)
			for i := range list {
				list[i] = filepath.Base(list[i])
			}
			return list
		}
		add(before)
		require.NoError(t, sp.Pass(t.Context()))
		require.Empty(t, files())
		sp.Drain()
		add(2)
		require.NoError(t, sp.Pass(t.Context()))
		require.Len(t, files(), 2, "sent, but not in state.json")
		require.Zero(t, sp.Pending(id))
		add(2)
		require.NoError(t, sp.End(id, "gateway_shutdown", nil, nil))
		require.NoError(t, sp.Close(id))
		require.NoError(t, sp.Shutdown())
		require.True(t, slices.IsSorted(files()))
		require.Len(t, files(), 4)

		for range 2 { // the next one stops too, after it sent all but the finish
			next := openSpool(t, dir, up, 0)
			require.EqualValues(t, 4*size, next.Total())
			up.noFinish = true
			require.Error(t, next.Pass(t.Context()))
			up.noFinish = false
			require.NoError(t, next.Shutdown())
		}
		last := openSpool(t, dir, up, 0)
		require.NoError(t, last.Pass(t.Context()))
		require.Len(t, up.chunks[id], before+4)
		require.True(t, up.finished[id])
		require.Equal(t, "gateway_shutdown", up.ends[id])
		require.NoDirExists(t, filepath.Join(dir, "rejected"))
		require.NoDirExists(t, filepath.Join(dir, id.String()))
	}
}
