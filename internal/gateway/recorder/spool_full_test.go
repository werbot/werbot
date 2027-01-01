//go:build unix

package recorder_test

import (
	"crypto/rand"
	"log/slog"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/gateway/recorder"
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

// A recording whose rest finds the disk full, or an fsync that fails, is not whole.
func TestRecordingRestNotWritten(t *testing.T) {
	for _, format := range []string{"asciicast", "querylog"} {
		for name, broken := range map[string]func(*testing.T, *recorder.Spool){
			"disk full":    func(t *testing.T, _ *recorder.Spool) { fillDisk(t) },
			"failed fsync": func(_ *testing.T, sp *recorder.Spool) { sp.SetSync(func(*os.File) error { return errDisk }) },
		} {
			t.Run(format+"/"+name, func(t *testing.T) {
				sp := openSpool(t, t.TempDir(), &fakeUploader{}, 0)
				r := recorder.New(uuid.New(), 80, 24, sp, recorder.Options{Format: format, Logger: slog.New(slog.DiscardHandler)})
				text := make([]byte, 8<<10)
				_, _ = rand.Read(text)
				r.Output(text)
				_ = r.Event(text)
				broken(t, sp)
				require.Error(t, r.Flush())
				require.Zero(t, sp.Total())
			})
		}
	}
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
	// Measured on 1, 2, 4 and 8 processors: 1.4 for a chunk at most. That no question holds
	// up the delivery is for TestSpoolSendsBesideWriters.
	require.Less(t, asked.Load(), int64(40*chunks))
}
