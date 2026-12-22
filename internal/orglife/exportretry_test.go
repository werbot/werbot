package orglife

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/recstore"
)

// TestExportReadsAgain: a recording whose read failed is read again, three times
// in all; one that cannot be read for good is not, nor one of an attempt that is
// over.
func TestExportReadsAgain(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct {
		fail         error
		failures     int
		stop         bool
		reads        int
		want, result string
	}{
		"fails once":   {apperr.ErrUnavailable, 1, false, 2, "", "ready fs"},
		"fails twice":  {apperr.ErrUnavailable, 2, false, 3, "", "ready fs"},
		"fails always": {apperr.ErrUnavailable, 9, false, 3, "unavailable", "running fs"},
		"damaged":      {recstore.ErrChain, 9, false, 1, "", "ready fs"},
		"server stops": {apperr.ErrUnavailable, 9, true, 1, "context canceled", "running fs"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newJobRig(t)
			id := r.record(t, r.a, "fs", "one", "two")
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			reads := 0
			r.rec.before = func(context.Context, uuid.UUID) {
				if reads++; reads <= c.failures {
					r.rec.fail[id] = c.fail
				} else {
					delete(r.rec.fail, id)
				}
				if c.stop {
					stop()
				}
			}
			err := r.work(ctx, r.worker, r.ofA, jobs.QueueOrgExport, 1)
			assert.Equal(t, c.reads, reads)
			assert.Equal(t, c.reads-1, strings.Count(r.log.String(), "is read again"))
			assert.Contains(t, r.columns(t, r.ofA), c.result)
			r.requireBUntouched(t)
			if c.want != "" {
				require.ErrorContains(t, err, c.want)
				assert.Empty(t, r.stored(t))
				return
			}
			require.NoError(t, err)
			m, files, _ := r.open(t, r.ofA)
			assert.Equal(t, c.fail != recstore.ErrChain, m.Complete)
			if m.Complete {
				assert.Equal(t, "two", files["recordings/"+id.String()+"/00000001.gz"])
			}
		})
	}
}

// TestExportEndsAfterFailedRead: a recording whose first read failed and that is
// deleted before the next one is let go; one that is still there is skipped with
// the reason of the next read.
func TestExportEndsAfterFailedRead(t *testing.T) {
	t.Parallel()
	for name, deleted := range map[string]bool{"deleted": true, "damaged": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newJobRig(t)
			bad, good := r.record(t, r.a, "fs", "bad"), r.record(t, r.a, "fs", "good")
			r.rec.fail[bad] = apperr.ErrUnavailable
			reads := 0
			r.rec.before = func(_ context.Context, id uuid.UUID) {
				if id != bad {
					return
				}
				if reads++; reads > 1 {
					r.rec.fail[bad] = recstore.ErrChain
				} else if deleted {
					r.exec(t, "DELETE FROM recording WHERE session_id = $1", bad)
				}
			}
			require.NoError(t, r.first(t))
			m, files, _ := r.open(t, r.ofA)
			assert.Equal(t, "good", files["recordings/"+good.String()+"/00000000.gz"])
			assert.Equal(t, deleted, m.Complete)
			if deleted {
				assert.Equal(t, 1, reads)
				assert.Empty(t, m.SkippedRecordings)
				assert.Contains(t, r.log.String(), "recordings=1", "deleted")
			} else {
				assert.Equal(t, 2, reads)
				assert.Equal(t, []SkippedRecording{{bad, SkipChainMismatch}}, m.SkippedRecordings)
			}
			r.requireBUntouched(t)
		})
	}
}

// TestExportPauseEnds: the pause before another read ends with the attempt.
func TestExportPauseEnds(t *testing.T) {
	// Not parallel: it sets a time limit that load can use up.
	r := newJobRig(t)
	r.rec.fail[r.record(t, r.a, "fs", "x")] = apperr.ErrUnavailable
	r.worker.pause, r.worker.timeout = time.Hour, 2*time.Second
	require.ErrorIs(t, r.first(t), errTooSlow)
	assert.Equal(t, "failed - - too_slow 0 -", r.columns(t, r.ofA))
	r.requireBUntouched(t)
}
