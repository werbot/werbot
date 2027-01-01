package recorder_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	gatewayv1 "github.com/werbot/werbot/gen/gateway/v1"
	"github.com/werbot/werbot/internal/gateway/recorder"
)

// steppedUploader is a slow server: every chunk is announced on begun and
// stored once the test sends on next.
type steppedUploader struct {
	*reporter
	begun   chan int
	next    chan struct{}
	endCode atomic.Uint32 // connect.Code EndSession fails with; 0: none
	refused atomic.Int32  // EndSession calls failed with endCode
}

func newSteppedUploader() *steppedUploader {
	return &steppedUploader{reporter: newReporter(), begun: make(chan int), next: make(chan struct{})}
}

func (u *steppedUploader) UploadChunk(ctx context.Context, id uuid.UUID, seq int, hash, gz []byte) error {
	select {
	case u.begun <- seq:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case <-u.next:
	case <-ctx.Done():
		return ctx.Err()
	}
	return u.reporter.UploadChunk(ctx, id, seq, hash, gz)
}

func (u *steppedUploader) EndSession(ctx context.Context, id uuid.UUID, reason string, c *gatewayv1.SessionCounters, r *recorder.SessionResult) error {
	if c := u.endCode.Load(); c != 0 {
		u.refused.Add(1)
		return connect.NewError(connect.Code(c), errors.New("end"))
	}
	return u.reporter.EndSession(ctx, id, reason, c, r)
}

// begin waits until the upload of chunk seq has begun.
func (u *steppedUploader) begin(t *testing.T, seq int) {
	t.Helper()
	select {
	case got := <-u.begun:
		require.Equal(t, seq, got)
	case <-time.After(5 * time.Second):
		t.Fatalf("the upload of chunk %d did not begin", seq)
	}
}

// endFailedAgain waits until an end failed with endCode a second time: what the
// first failure led to has happened by then.
func (u *steppedUploader) endFailedAgain(t *testing.T) {
	t.Helper()
	require.Eventually(t, func() bool { return u.refused.Load() >= 2 }, 5*time.Second, time.Millisecond)
}

// store lets the chunk that has begun reach the server.
func (u *steppedUploader) store() { u.next <- struct{}{} }

// An end that arrives while a long recording uploads goes out after the chunk
// on its way, not after the recording; the reports spooled before it go first.
func TestSpoolEndOvertakesUpload(t *testing.T) {
	up := newSteppedUploader()
	sp := openSpool(t, t.TempDir(), up, 0)
	long, short := uuid.New(), uuid.New()
	_, _ = appendN(t, sp, long, 4)
	runSpool(t, sp)

	up.begin(t, 0)
	require.NoError(t, sp.Report("test.revoked", []byte("r1")))
	require.NoError(t, sp.End(short, "closed", nil, nil))
	up.store()
	up.begin(t, 1)
	require.Equal(t, []string{fmt.Sprintf("chunk %s 0", long), "report test.revoked r1", fmt.Sprintf("end %s closed", short)}, up.journal())
	require.Empty(t, sp.PendingEnds())

	// the recording's own end overtakes its chunks too, never its finish
	require.NoError(t, sp.End(long, "closed", nil, nil))
	require.NoError(t, sp.Close(long))
	for seq := 1; seq < 3; seq++ {
		up.store()
		up.begin(t, seq+1)
	}
	up.store()
	finish := fmt.Sprintf("finish %s 4", long)
	require.Eventually(t, func() bool { return up.count(finish) == 1 }, 5*time.Second, 5*time.Millisecond)
	require.Equal(t, []string{fmt.Sprintf("chunk %s 1", long), fmt.Sprintf("end %s closed", long),
		fmt.Sprintf("chunk %s 2", long), fmt.Sprintf("chunk %s 3", long), finish}, up.journal()[3:])
}

// Ends that arrive during one chunk go out together, in ascending id order.
func TestSpoolOvertakingEndsKeepOrder(t *testing.T) {
	up := newSteppedUploader()
	sp := openSpool(t, t.TempDir(), up, 0)
	long := uuid.New()
	_, _ = appendN(t, sp, long, 2)
	runSpool(t, sp)
	up.begin(t, 0)
	ids := []uuid.UUID{uuid.MustParse("00000000-0000-4000-8000-000000000001"), uuid.MustParse("00000000-0000-4000-8000-000000000002"),
		uuid.MustParse("00000000-0000-4000-8000-000000000003")}
	want := []string{fmt.Sprintf("chunk %s 0", long)}
	for i := range ids {
		require.NoError(t, sp.End(ids[len(ids)-1-i], "closed", nil, nil))
		want = append(want, fmt.Sprintf("end %s closed", ids[i]))
	}
	up.store()
	up.begin(t, 1)
	require.Equal(t, want, up.journal())
	up.store()
}

// An end that fails during an upload stays pending and goes out, once, after the
// fault. The upload goes on, unless the server is out of reach.
func TestSpoolOvertakingEndFails(t *testing.T) {
	for _, code := range []connect.Code{connect.CodeUnavailable, connect.CodeInternal} {
		t.Run(code.String(), func(t *testing.T) {
			up := newSteppedUploader()
			sp := openSpool(t, t.TempDir(), up, 0)
			long, short := uuid.New(), uuid.New()
			_, _ = appendN(t, sp, long, 2)
			require.NoError(t, sp.Close(long))
			runSpool(t, sp)
			up.begin(t, 0)
			require.NoError(t, sp.End(short, "closed", nil, nil))
			up.endCode.Store(uint32(code))
			up.store()
			if code == connect.CodeInternal {
				up.begin(t, 1) // while the end still fails
			} else {
				up.endFailedAgain(t) // a chunk sent first would block the worker: no second try
			}
			require.Equal(t, []uuid.UUID{short}, sp.PendingEnds())
			up.endCode.Store(0)
			if code != connect.CodeInternal {
				up.begin(t, 1)
			}
			up.store()
			end, finish := fmt.Sprintf("end %s closed", short), fmt.Sprintf("finish %s 2", long)
			require.Eventually(t, func() bool { return up.count(finish) == 1 && up.count(end) == 1 }, 5*time.Second, time.Millisecond)
			require.Empty(t, sp.PendingEnds())
		})
	}
}

// A report that fails while ends overtake a long upload is not given up: only
// retries of its own count toward its limit. It goes out once the fault is over.
func TestSpoolReportSurvivesOvertakingEnds(t *testing.T) {
	const chunks = 20 // more than the retries a report may fail
	dir := t.TempDir()
	up := newSteppedUploader()
	up.setCode(func(string) connect.Code { return connect.CodeInternal })
	sp, err := recorder.OpenSpool(dir, up, recorder.SpoolOptions{RetryMin: time.Hour, RetryMax: time.Hour}, slog.New(slog.DiscardHandler)) // no retry of its own
	require.NoError(t, err)
	long := uuid.New()
	_, _ = appendN(t, sp, long, chunks)
	runSpool(t, sp)
	up.begin(t, 0)
	require.NoError(t, sp.Report("test.revoked", []byte("r1")))
	for seq := 1; seq < chunks; seq++ {
		require.NoError(t, sp.End(uuid.New(), "closed", nil, nil))
		up.store()
		up.begin(t, seq)
	}
	require.Equal(t, chunks-1, up.triesOf("r1"), "every end tried the report first")
	require.Empty(t, sp.PendingEnds(), "the report holds back no end")
	require.NoDirExists(t, filepath.Join(dir, "rejected"))
	require.Zero(t, up.count("report test.revoked r1"))

	up.setCode(nil)
	require.NoError(t, sp.End(uuid.New(), "closed", nil, nil))
	up.store()
	require.Eventually(t, func() bool { return up.count("report test.revoked r1") == 1 }, 5*time.Second, time.Millisecond)
	require.NoDirExists(t, filepath.Join(dir, "rejected"))
}

// A recording is not finished while its own end fails: the finish waits for the end.
func TestSpoolFinishNeverOvertakesEnd(t *testing.T) {
	up := newSteppedUploader()
	sp := openSpool(t, t.TempDir(), up, 0)
	id := uuid.New()
	_, _ = appendN(t, sp, id, 1)
	runSpool(t, sp)
	up.begin(t, 0)
	require.NoError(t, sp.End(id, "closed", nil, nil))
	require.NoError(t, sp.Close(id))
	up.endCode.Store(uint32(connect.CodeInternal)) // the server answers, only the end fails
	up.store()
	up.endFailedAgain(t) // a finish would show up by now
	chunk, end, finish := fmt.Sprintf("chunk %s 0", id), fmt.Sprintf("end %s closed", id), fmt.Sprintf("finish %s 1", id)
	require.Equal(t, []string{chunk}, up.journal())
	up.endCode.Store(0)
	require.Eventually(t, func() bool { return up.count(finish) == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, []string{chunk, end, finish}, up.journal())
}

// A recording whose end is refused during its upload moves aside once; no
// further chunk of it is sent and the spool goes on.
func TestSpoolOvertakingEndRefused(t *testing.T) {
	dir := t.TempDir()
	up := newSteppedUploader()
	sp := openSpool(t, dir, up, 0)
	long := uuid.New()
	_, _ = appendN(t, sp, long, 2)
	runSpool(t, sp)
	up.begin(t, 0)
	require.NoError(t, sp.End(long, "closed", nil, nil))
	up.endCode.Store(uint32(connect.CodeFailedPrecondition))
	up.store()
	require.Eventually(t, func() bool { return len(sp.PendingEnds()) == 0 }, 5*time.Second, time.Millisecond)
	up.endCode.Store(0)

	next := uuid.New()
	require.NoError(t, sp.End(next, "closed", nil, nil))
	require.Eventually(t, func() bool { return up.count(fmt.Sprintf("end %s closed", next)) == 1 }, 5*time.Second, time.Millisecond)
	require.Equal(t, []string{fmt.Sprintf("chunk %s 0", long), fmt.Sprintf("end %s closed", next)}, up.journal())
	entries, err := os.ReadDir(filepath.Join(dir, "rejected"))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Zero(t, sp.Total())
}
