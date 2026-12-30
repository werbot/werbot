//go:build unix

package recorder_test

import (
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fillDisk leaves room for 1 KiB a file until restore or the end of the test.
// RLIMIT_FSIZE stands in for a full disk: a write past the limit fails with EFBIG
// (the Go runtime ignores SIGXFSZ).
func fillDisk(t *testing.T) (restore func()) {
	t.Helper()
	var lim syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_FSIZE, &lim))
	full := lim
	full.Cur = 1 << 10
	require.NoError(t, syscall.Setrlimit(syscall.RLIMIT_FSIZE, &full))
	restore = func() { _ = syscall.Setrlimit(syscall.RLIMIT_FSIZE, &lim) }
	t.Cleanup(restore)
	return restore
}

// A disk with room for an empty file but not for a chunk keeps the spool unwritable.
func TestSpoolWritableNeedsRoomForAChunk(t *testing.T) {
	sp := openSpool(t, t.TempDir(), &fakeUploader{}, 0)
	restore := fillDisk(t)

	require.Error(t, sp.Append(uuid.New(), 0, make([]byte, 32), make([]byte, 4<<10)), "the chunk does not fit")
	require.False(t, sp.Writable(), "an empty probe file still fits")
	restore()
	require.True(t, sp.Writable())
}

// While the disk is full and 64 sign-ins at a time ask for room, the chunks go out that
// make it. It counts the questions for each chunk, not time.
func TestSpoolFullDiskDrains(t *testing.T) {
	const chunks = 1000 // with 200 the average varies by the factor of ten
	up := &fakeUploader{}
	sp := openSpool(t, t.TempDir(), up, 0)
	_, _ = appendN(t, sp, uuid.New(), chunks)
	fillDisk(t)
	require.Error(t, sp.Append(uuid.New(), 0, make([]byte, 32), make([]byte, 4<<10)))

	var asked atomic.Int64
	var wg sync.WaitGroup
	for range 64 {
		wg.Go(func() {
			for sp.Total() > 0 {
				assert.False(t, sp.Writable())
				asked.Add(1)
			}
		})
	}
	runSpool(t, sp)
	wg.Wait()
	t.Logf("asked %d times while %d chunks went out", asked.Load(), chunks)
	// Measured on 1, 2 and 4 processors: at most 21 for a chunk, and 63 to 131 when the
	// questions do not queue in Spool.writers.
	require.Less(t, asked.Load(), int64(40*chunks))
}
