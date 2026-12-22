package orglife

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session/recstore"
)

// TestExportSkips: a recording that cannot be read for good is listed with its
// reason, the others are in the archive, and nobody calls the export complete.
func TestExportSkips(t *testing.T) {
	const gone = "org:0123456789abcdef0123456789abcdef"
	for name, c := range map[string]struct {
		kind   string
		fail   error
		sql    string // on the recording
		reason string
	}{
		"bucket removed":    {kind: gone, reason: SkipStorageRemoved},
		"store of the past": {kind: "s3", reason: SkipStorageRemoved},
		"key lost":          {kind: "fs", fail: fmt.Errorf("x: %w", orgkey.ErrNoKey), reason: SkipKeyLost},
		"key replaced":      {kind: "fs", fail: errors.Join(apperr.ErrFailedPrecondition, secretbox.ErrUnknownKey), reason: SkipKeyLost},
		"chunk missing":     {kind: "fs", fail: fmt.Errorf("x: %w", fs.ErrNotExist), reason: SkipChunkMissing},
		"chunk damaged":     {kind: "fs", fail: fmt.Errorf("x: %w", recstore.ErrChunkDamaged), reason: SkipChainMismatch},
		"other chain":       {kind: "fs", fail: recstore.ErrChain, reason: SkipChainMismatch},
		"never finished":    {kind: "fs", sql: "UPDATE recording SET final_hash = NULL WHERE session_id = $1", reason: SkipNotFinished},
	} {
		t.Run(name, func(t *testing.T) {
			r := newJobRig(t)
			bad, good := r.record(t, r.a, c.kind, "bad", "bad"), r.record(t, r.a, "fs", "good")
			r.rec.fail[bad] = c.fail
			if c.sql != "" {
				r.exec(t, c.sql, bad)
			}
			require.NoError(t, r.first(t))
			m, files, _ := r.open(t, r.ofA)
			assert.Equal(t, []SkippedRecording{{bad, c.reason}}, m.SkippedRecordings)
			assert.False(t, m.Complete)
			assert.Equal(t, "good", files["recordings/"+good.String()+"/00000000.gz"])
			assert.NotContains(t, files, "recordings/"+bad.String()+"/manifest.json")
			assert.Equal(t, "ready fs "+place(r.ofA)+" - 1 true", r.columns(t, r.ofA))
			assert.Equal(t, `system org_export.ready org_export {"complete": false, "skipped_recordings": 1}`, r.audited(t, r.ofA))
			r.requireBUntouched(t)
		})
	}
}

// TestExportMeanwhile: a recording that is deleted while the export runs is
// neither in the archive nor missing, before its turn, in it or after it; one that
// its gateway finishes late is still taken; one that begins is none of it.
func TestExportMeanwhile(t *testing.T) {
	r := newJobRig(t)
	const remove = "DELETE FROM recording WHERE session_id = $1"
	first := r.record(t, r.a, "fs", "first")
	before, during, after := r.record(t, r.a, "fs", "before"), r.record(t, r.a, "fs", "during"), r.record(t, r.a, "fs", "after")
	late := r.record(t, r.a, "fs", "late")
	r.exec(t, "UPDATE recording SET final_hash = NULL WHERE session_id = $1", late)
	for i, id := range []uuid.UUID{first, before, during, after} { // the order of the export
		r.exec(t, "UPDATE session SET started_at = now() - interval '1 hour' + $2 * interval '1 minute' WHERE id = $1", id, i)
	}
	r.rec.before = func(_ context.Context, id uuid.UUID) {
		switch id {
		case first:
			r.exec(t, remove, before)
			r.exec(t, "UPDATE recording SET final_hash = decode(repeat('00', 32), 'hex') WHERE session_id = $1", late)
			r.recording(t, r.a, "fs") // it runs
		case during:
			r.exec(t, remove, during)
			r.rec.fail[during] = apperr.ErrNotFound
		case after: // retention has deleted the chunks and not yet the row
			r.rec.fail[after] = fs.ErrNotExist
		case late:
			r.exec(t, remove, after)
		}
	}
	require.NoError(t, r.first(t))
	assert.Contains(t, r.log.String(), "recordings=3", "deleted")
	assert.NotContains(t, r.log.String(), "is read again")
	m, files, _ := r.open(t, r.ofA)
	assert.Empty(t, m.SkippedRecordings)
	assert.True(t, m.Complete)
	for id, there := range map[uuid.UUID]bool{first: true, late: true, before: false, during: false, after: false} {
		_, ok := files["recordings/"+id.String()+"/manifest.json"]
		assert.Equal(t, there, ok)
	}
	r.requireBUntouched(t)
}

// TestExportCountsEveryRecording: a recording that the archive and the lists do
// not account for fails the attempt, whatever lost it.
func TestExportCountsEveryRecording(t *testing.T) {
	r := newJobRig(t)
	id := r.record(t, r.a, "fs", "x")
	a, _ := testArchive(t, t.TempDir())
	skipped, err := r.worker.writeRecordings(t.Context(), a, r.a.ID, []uuid.UUID{id}, false)
	require.NoError(t, err, "control")
	assert.Empty(t, skipped)
	a.files = nil
	_, err = r.worker.writeRecordings(t.Context(), a, r.a.ID, nil, false)
	require.NoError(t, err, "control: nothing is there and nothing was asked for")
	_, err = r.worker.writeRecordings(t.Context(), a, r.a.ID, []uuid.UUID{r.record(t, r.a, "s3", "y"), r.record(t, r.b, "fs", "of B")}, false)
	require.NoError(t, err, "one skipped, the row of the other is not there for A")
	b, _ := testArchive(t, t.TempDir())
	r.rec.before = func(context.Context, uuid.UUID) { b.files = append(b.files, ExportFile{Path: recordingsDir + "x"}) }
	_, err = r.worker.writeRecordings(t.Context(), b, r.a.ID, []uuid.UUID{id}, false)
	require.ErrorContains(t, err, "of 1 recordings 2 are in the archive")
}

// betweenReads runs do before each statement about recordings but the first one.
type betweenReads struct {
	do    func()
	reads atomic.Int32
}

func (b *betweenReads) TraceQueryStart(ctx context.Context, _ *pgx.Conn, q pgx.TraceQueryStartData) context.Context {
	if strings.Contains(q.SQL, "FROM recording") && b.reads.Add(1) > 1 {
		b.do()
	}
	return ctx
}

func (*betweenReads) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestExportListIsOfOneMoment: a session that ends while the list is made is
// either listed or counted as running, never both or neither.
func TestExportListIsOfOneMoment(t *testing.T) {
	r := newJobRig(t)
	r.record(t, r.a, "fs", "x")
	cfg := r.pool.Config()
	cfg.ConnConfig.Tracer = &betweenReads{do: func() {
		r.exec(t, "UPDATE session SET ended_at = now(), end_reason = 'closed' WHERE id = $1", r.a.Session)
	}}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	r.worker.pool = pool
	l, err := r.worker.listRecordings(t.Context(), r.a.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, l.running)
	assert.Len(t, l.sessions, 1)
	r.worker.pool = r.pool
	l, err = r.worker.listRecordings(t.Context(), r.a.ID)
	require.NoError(t, err)
	assert.Zero(t, l.running)
	assert.Len(t, l.sessions, 2, "control: it has ended")
	r.requireBUntouched(t)
}

// TestExportDiskFails: an error of the disk of the server is not taken for a
// chunk that is missing in the storage.
func TestExportDiskFails(t *testing.T) {
	r := newJobRig(t)
	r.record(t, r.a, "fs", "x")
	r.during(func(context.Context) { require.NoError(t, os.RemoveAll(r.dataDir)) })
	require.ErrorIs(t, r.first(t), fs.ErrNotExist)
	assert.NotContains(t, r.log.String(), "is read again", "the archive cannot be used any more")
	assert.Contains(t, r.columns(t, r.ofA), "running")
	assert.Empty(t, r.stored(t))
	require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 2))
	m, _, _ := r.open(t, r.ofA)
	assert.True(t, m.Complete)
	r.requireBUntouched(t)
}

// TestExportSettingsUnread: a recording whose storage cannot be found out, since
// the settings of the own bucket cannot be read, is not taken for one whose
// storage was removed.
func TestExportSettingsUnread(t *testing.T) {
	r := newJobRig(t)
	id := r.record(t, r.a, r.own(t), "in the bucket")
	stores := r.replica(t)
	read := func() (string, error) {
		a, _ := testArchive(t, t.TempDir())
		return r.exports(stores).writeRecording(t.Context(), a, r.a.ID, id, true)
	}
	reason, err := read()
	require.NoError(t, err, "control")
	assert.Empty(t, reason)
	stores.keys.Close() // the settings are read with its connections
	reason, err = read()
	require.Error(t, err)
	assert.Empty(t, reason)
	r.requireBUntouched(t)
}

// TestExportReadsAgain: a recording whose read failed is read again, three times
// in all; one that cannot be read for good is not, nor one of an attempt that is
// over.
func TestExportReadsAgain(t *testing.T) {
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

// TestExportPauseEnds: the pause before another read ends with the attempt.
func TestExportPauseEnds(t *testing.T) {
	r := newJobRig(t)
	r.rec.fail[r.record(t, r.a, "fs", "x")] = apperr.ErrUnavailable
	r.worker.pause, r.worker.timeout = time.Hour, 2*time.Second
	require.ErrorIs(t, r.first(t), errTooSlow)
	assert.Equal(t, "failed - - timeout 0 -", r.columns(t, r.ofA))
	r.requireBUntouched(t)
}
