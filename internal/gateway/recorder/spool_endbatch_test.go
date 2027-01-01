package recorder_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
)

// hookUploader runs onEnd before the server takes an end; an error of it is the answer.
type hookUploader struct {
	*fakeUploader
	onEnd func(id uuid.UUID) error
}

func (u *hookUploader) EndSession(ctx context.Context, id uuid.UUID, reason string, c *gatewayv1.SessionCounters, r *recorder.SessionResult) error {
	if err := u.onEnd(id); err != nil {
		return err
	}
	return u.fakeUploader.EndSession(ctx, id, reason, c, r)
}

// numbered is the n-th session id in the order in which ends go out.
func numbered(n int) uuid.UUID {
	return uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012d", n))
}

// endAll spools the ends of n numbered sessions.
func endAll(t *testing.T, sp *recorder.Spool, n int) {
	t.Helper()
	for i := range n {
		require.NoError(t, sp.End(numbered(i), "closed", nil, nil))
	}
}

// Ends and chunks go out while others write to the disk: here every place for a write is
// taken by an fsync that does not return, and more writers wait. The same holds for the
// writes with which a full disk is tried.
func TestSpoolSendsBesideWriters(t *testing.T) {
	const writers, places = 128, 64
	for name, held := range map[string]int32{"writers": places, "questions for room": 1} {
		t.Run(name, func(t *testing.T) {
			failed := held == 1
			dir, up := t.TempDir(), &fakeUploader{}
			sp := openSpool(t, dir, up, 0)
			ended, recorded := uuid.New(), uuid.New()
			require.NoError(t, sp.End(ended, "closed", nil, nil))
			_, _ = appendN(t, sp, recorded, 2)
			if failed {
				sp.SetSync(func(*os.File) error { return errDisk })
				require.Error(t, sp.End(uuid.New(), "closed", nil, nil))
			}
			var inside atomic.Int32
			release := make(chan struct{})
			sp.SetSync(func(*os.File) error { inside.Add(1); <-release; return nil })
			var wg sync.WaitGroup
			for range writers {
				wg.Go(func() {
					if failed {
						assert.True(t, sp.Writable())
						return
					}
					assert.NoError(t, sp.Append(uuid.New(), 0, make([]byte, 32), []byte("gz")))
				})
			}
			require.Eventually(t, func() bool { return inside.Load() == held }, 5*time.Second, time.Millisecond)

			pass := later(func() error { return sp.Pass(t.Context()) })
			select {
			case err := <-pass:
				assert.NoError(t, err)
				assert.Equal(t, []string{fmt.Sprintf("end %s closed", ended), fmt.Sprintf("chunk %s 0", recorded), fmt.Sprintf("chunk %s 1", recorded)}, up.journal())
			case <-time.After(5 * time.Second):
				t.Error("the delivery waits for the disk of the writers")
			}
			close(release)
			wg.Wait()
		})
	}
}

// A gateway that dies at any moment of the delivery loses no end: what the server has
// not taken is on the disk. At most one batch goes out twice.
func TestSpoolEndsSurviveCrash(t *testing.T) {
	const ends, batch = 130, 64
	dir := t.TempDir()
	taken := 0 // Run only
	left := map[int]string{}
	up := &hookUploader{fakeUploader: &fakeUploader{}}
	up.onEnd = func(id uuid.UUID) error {
		if id != numbered(taken) {
			return fmt.Errorf("end %s is not number %d", id, taken)
		}
		if taken%batch < 2 || taken%batch == batch-1 {
			left[taken] = filepath.Join(t.TempDir(), "spool") // the disk as a crash leaves it here
			if err := os.CopyFS(left[taken], os.DirFS(dir)); err != nil {
				return err
			}
		}
		taken++
		return nil
	}
	sp := openSpool(t, dir, up, 0)
	endAll(t, sp, ends)
	runSpool(t, sp)
	require.Eventually(t, func() bool { return len(sp.PendingEnds()) == 0 }, 10*time.Second, time.Millisecond)
	require.Len(t, up.journal(), ends)

	require.Len(t, left, 8)
	for taken, dir := range left {
		next := &fakeUploader{}
		sp := openSpool(t, dir, next, 0)
		var want []string
		for i := taken - taken%batch; i < ends; i++ {
			want = append(want, fmt.Sprintf("end %s closed", numbered(i)))
		}
		runSpool(t, sp)
		require.Eventually(t, func() bool { return len(sp.PendingEnds()) == 0 }, 10*time.Second, time.Millisecond)
		require.Equal(t, want, next.journal(), "after a crash with %d ends taken", taken)
	}
}

// The last chunk of a session may come after its end, also while that end is
// delivered but still on the disk: it goes out, and the recording is finished.
func TestSpoolLastChunkBesideDeliveredEnd(t *testing.T) {
	up := &hookUploader{fakeUploader: &fakeUploader{}}
	dir := t.TempDir()
	sp := openSpool(t, dir, up, 0)
	first := numbered(0)
	up.setChunkCode(func(int) connect.Code { return connect.CodeUnavailable }) // its store is down at first
	up.onEnd = func(id uuid.UUID) error {
		if id != numbered(1) {
			return nil
		}
		if err := sp.Append(first, 0, make([]byte, 32), []byte("gz")); err != nil {
			return err
		}
		return sp.Close(first)
	}
	endAll(t, sp, 3)
	runSpool(t, sp)
	require.Eventually(t, func() bool { return len(sp.PendingEnds()) == 0 }, 5*time.Second, time.Millisecond)
	require.NoFileExists(t, filepath.Join(dir, first.String(), "end.json"))
	require.FileExists(t, filepath.Join(dir, first.String(), "00000000.chunk"))
	up.setChunkCode(nil)
	want := []string{fmt.Sprintf("end %s closed", first), fmt.Sprintf("end %s closed", numbered(1)), fmt.Sprintf("end %s closed", numbered(2)),
		fmt.Sprintf("chunk %s 0", first), fmt.Sprintf("finish %s 1", first)}
	require.Eventually(t, func() bool { return len(up.journal()) == len(want) }, 5*time.Second, time.Millisecond)
	require.Equal(t, want, up.journal())
}

// An end that fails in the middle holds back the later ones, not those before it: they
// are delivered once. A refused one moves aside.
func TestSpoolEndFailsAmongOthers(t *testing.T) {
	for code, held := range map[connect.Code][]uuid.UUID{
		connect.CodeInternal: {numbered(1), numbered(2)},
		connect.CodeNotFound: {},
	} {
		t.Run(code.String(), func(t *testing.T) {
			dir := t.TempDir()
			up := &hookUploader{fakeUploader: &fakeUploader{}}
			var tries atomic.Int32
			var fixed atomic.Bool
			up.onEnd = func(id uuid.UUID) error {
				if id != numbered(1) || fixed.Load() {
					return nil
				}
				tries.Add(1)
				return connect.NewError(code, context.DeadlineExceeded)
			}
			sp := openSpool(t, dir, up, 0)
			endAll(t, sp, 3)
			runSpool(t, sp)
			want := []string{fmt.Sprintf("end %s closed", numbered(0)), fmt.Sprintf("end %s closed", numbered(2))}
			tried := func(n int32) func() bool { return func() bool { return tries.Load() >= n } }
			require.Eventually(t, tried(1), 5*time.Second, time.Millisecond)
			if len(held) > 0 {
				require.Eventually(t, tried(2), 5*time.Second, time.Millisecond)
				require.Equal(t, held, sp.PendingEnds())
				want = []string{want[0], fmt.Sprintf("end %s closed", numbered(1)), want[1]}
			}
			fixed.Store(true)
			require.Eventually(t, func() bool { return len(sp.PendingEnds()) == 0 }, 5*time.Second, time.Millisecond)
			require.Equal(t, want, up.journal())
		})
	}
}

// failingReporter runs during at its first report and then fails it.
type failingReporter struct {
	*reporter
	during func() // Run only
}

func (u *failingReporter) ModuleCall(ctx context.Context, method string, req []byte) ([]byte, error) {
	if f := u.during; f != nil {
		u.during = nil
		f()
		return nil, connect.NewError(connect.CodeInternal, context.DeadlineExceeded)
	}
	return u.reporter.ModuleCall(ctx, method, req)
}

// An end spooled while the reports go out waits for the next pass: a report of its
// session may stand behind the one that has just failed.
func TestSpoolEndWaitsForItsReport(t *testing.T) {
	up := &failingReporter{reporter: newReporter()}
	sp := openSpool(t, t.TempDir(), up, 0)
	id := numbered(0)
	up.during = func() {
		assert.NoError(t, sp.Report("test.revoked", []byte("r2")))
		assert.NoError(t, sp.End(id, "closed", nil, nil))
	}
	require.NoError(t, sp.Report("test.revoked", []byte("r1")))
	runSpool(t, sp)
	require.Eventually(t, func() bool { return len(up.journal()) == 3 }, 5*time.Second, time.Millisecond)
	require.Equal(t, []string{"report test.revoked r1", "report test.revoked r2", fmt.Sprintf("end %s closed", id)}, up.journal())
}
