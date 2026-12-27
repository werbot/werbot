package orglife

import (
	"context"
	"io"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/sdk"
)

// slowly waits for d or for the end of ctx.
func slowly(ctx context.Context, d time.Duration) error {
	select {
	case <-time.After(d):
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// slowRecordings is a storage that needs chunk for each chunk of a recording.
type slowRecordings struct {
	*fakeRecordings
	chunk time.Duration
}

func (s slowRecordings) Chunks(ctx context.Context, org, id uuid.UUID, fn func(int, []byte) error) error {
	return s.fakeRecordings.Chunks(ctx, org, id, func(seq int, gz []byte) error {
		if err := slowly(ctx, s.chunk); err != nil {
			return err
		}
		return fn(seq, gz)
	})
}

// slowStore takes perSecond bytes of an object in a second.
type slowStore struct {
	installBucket
	perSecond int
}

func (s slowStore) WithPrefix(prefix string) recstore.Bucket {
	return slowStore{s.installBucket.WithPrefix(prefix), s.perSecond}
}

func (s slowStore) PutObject(ctx context.Context, key string, r io.Reader) (int64, error) {
	return s.installBucket.PutObject(ctx, key, slowReader{ctx, r, s.perSecond})
}

type slowReader struct {
	ctx       context.Context //nolint:containedctx // of the one upload that reads
	r         io.Reader
	perSecond int
}

func (r slowReader) Read(p []byte) (int, error) {
	if err := slowly(r.ctx, time.Second); err != nil {
		return 0, err
	}
	return r.r.Read(p[:min(len(p), r.perSecond)])
}

// inBubble runs the first attempt at the export of A in a bubble of synctest, where
// waiting takes no time, and returns how long it took there. change is for its
// worker, before for each transaction of it. The worker gets pools of its own: the
// timers of a connection belong to the bubble in which it was made.
func (r *jobRig) inBubble(t *testing.T, queue string, change func(*Exports), before func()) (took time.Duration, err error) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		cfg := r.pool.Config()
		cfg.MaxConns, cfg.MinConns, cfg.MinIdleConns = 2, 0, 0
		cfg.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
			if before != nil {
				before()
			}
			return true, nil
		}
		pool, poolErr := pgxpool.NewWithConfig(t.Context(), cfg)
		require.NoError(t, poolErr)
		defer pool.Close()
		e := r.exports(r.replica(t))
		e.pool = pool
		change(e)
		begin := time.Now()
		err = r.work(t.Context(), e, r.ofA, queue, 1)
		took = time.Since(begin)
	})
	return took, err
}

// TestExportWithoutProgressEnds: a storage that hardly answers, when it is read or
// when it is written, has the worker of either queue for one window. The export has
// failed as too slow then, without another attempt, and nothing of it is left.
func TestExportWithoutProgressEnds(t *testing.T) {
	t.Parallel()
	drops := slices.Repeat([]string{"x"}, 1000)
	for name, c := range map[string]struct {
		queue     string
		recording []string
		change    func(*testing.T, *jobRig) func(*Exports)
	}{
		"storage is read": {jobs.QueueOrgExport, drops, func(_ *testing.T, r *jobRig) func(*Exports) {
			return func(e *Exports) { e.rec = slowRecordings{r.rec, 4 * time.Second} }
		}},
		"own bucket is read": {jobs.QueueOrgExportOwn, drops, func(t *testing.T, r *jobRig) func(*Exports) {
			r.own(t)
			r.allow = func(context.Context, uuid.UUID) error { return sdk.ErrLimitReached } // the export goes to the installation
			return func(e *Exports) { e.rec = slowRecordings{r.rec, 4 * time.Second} }
		}},
		"storage is written": {jobs.QueueOrgExport, []string{string(noise(7, 8<<20))}, func(_ *testing.T, r *jobRig) func(*Exports) {
			return func(e *Exports) { e.stores.install = slowStore{r.install, 1 << 10} }
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newJobRig(t)
			change := c.change(t, r)
			r.record(t, r.a, "fs", c.recording...)
			took, err := r.inBubble(t, c.queue, change, nil)
			require.ErrorIs(t, err, errStandsStill)
			require.ErrorAs(t, err, new(*rivertype.JobCancelError), "not tried again")
			assert.InDelta(t, progressWindow, took, float64(time.Second))
			assert.Equal(t, "failed - - too_slow 0 -", r.columns(t, r.ofA))
			assert.Equal(t, `system org_export.failed org_export {"code": "too_slow"}`, r.audited(t, r.ofA))
			assert.Empty(t, r.stored(t))
			r.requireBUntouched(t)
		})
	}
}

// requireReady wants the export of A after more than least, with all its recordings.
func (r *jobRig) requireReady(t *testing.T, least, took time.Duration, err error) {
	t.Helper()
	require.NoError(t, err)
	assert.Greater(t, took, least, "control: longer than what could end it")
	m, _, _ := r.open(t, r.ofA)
	assert.True(t, m.Complete)
	r.requireBUntouched(t)
}

// TestExportSmallRecordingsGoOn: many recordings of a few bytes are progress.
func TestExportSmallRecordingsGoOn(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	for range 300 {
		r.record(t, r.a, "fs", strings.Repeat("x", 200))
	}
	took, err := r.inBubble(t, jobs.QueueOrgExport, func(e *Exports) { e.rec = slowRecordings{r.rec, 3 * time.Second} }, nil)
	r.requireReady(t, progressWindow+4*time.Minute, took, err)
}

// TestExportQuietRecordingsGoOn: sessions of a day with a small chunk every 10 seconds,
// from a storage that answers in 300 ms, eight at a time. Neither their bytes nor their
// number would be enough.
func TestExportQuietRecordingsGoOn(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	for range 3 {
		r.record(t, r.a, "fs", slices.Repeat([]string{string(noise(7, 250))}, 8640)...)
	}
	took, err := r.inBubble(t, jobs.QueueOrgExport, func(e *Exports) { e.rec = slowRecordings{r.rec, 300 * time.Millisecond / 8} }, nil)
	r.requireReady(t, progressWindow+5*time.Minute, took, err)
}

// TestExportLongRecordingGoesOn: one recording for several windows, at 20 KiB in a
// second, is progress while it is read and while it is written.
func TestExportLongRecordingGoesOn(t *testing.T) {
	t.Parallel()
	long := slices.Repeat([]string{string(noise(7, 100<<10))}, 360)
	for name, change := range map[string]func(*jobRig, *Exports){
		"read":    func(r *jobRig, e *Exports) { e.rec = slowRecordings{r.rec, 5 * time.Second} },
		"written": func(r *jobRig, e *Exports) { e.stores.install = slowStore{r.install, 20 << 10} },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newJobRig(t)
			r.record(t, r.a, "fs", long...)
			took, err := r.inBubble(t, jobs.QueueOrgExport, func(e *Exports) { change(r, e) }, nil)
			r.requireReady(t, 29*time.Minute, took, err)
		})
	}
}

// TestExportTablesDoNotCount: what comes before the first recording has
// ExportTimeout alone.
func TestExportTablesDoNotCount(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	r.record(t, r.a, "fs", "x")
	slow := true
	r.during(func(context.Context) { slow = false })
	took, err := r.inBubble(t, jobs.QueueOrgExport, func(*Exports) {}, func() {
		if slow {
			time.Sleep(time.Minute)
		}
	})
	r.requireReady(t, progressWindow+2*time.Minute, took, err)
}

// TestExportProgress: read bytes, stored bytes, recordings or chunks are enough, each for
// itself, and only what is done within a window counts for it.
func TestExportProgress(t *testing.T) {
	const less = progressBytes - 1
	for name, c := range map[string]struct {
		stored, read, recordings, chunks int
		after                            time.Duration // the attempt ends, from the call on
	}{
		"nothing":          {0, 0, 0, 0, time.Minute},
		"too little":       {less, less, progressRecordings - 1, progressChunks - 1, time.Minute},
		"stored":           {progressBytes, 0, 0, 0, progressWindow},
		"read":             {0, progressBytes, 0, 0, progressWindow},
		"small recordings": {0, 0, progressRecordings, 0, progressWindow},
		"small chunks":     {0, 0, 0, progressChunks, progressWindow},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var stopped time.Time
				p := &exportProgress{stop: func() { stopped = time.Now() }}
				p.add(progressBytes, progressBytes, progressRecordings, progressChunks) // nobody watches
				end := p.watch()
				time.Sleep(progressWindow - time.Minute)
				called := time.Now()
				p.add(c.stored, c.read, c.recordings, c.chunks)
				time.Sleep(progressWindow - time.Second)
				p.add(1, 1, 1, 1) // too late or too little
				time.Sleep(2 * time.Second)
				synctest.Wait()
				assert.Equal(t, c.after, stopped.Sub(called))
				end()

				stopped = time.Time{}
				p.watch()()
				p.add(progressBytes, 0, 0, 0)
				time.Sleep(2 * progressWindow)
				assert.Zero(t, stopped, "it is over")
			})
		})
	}
}
