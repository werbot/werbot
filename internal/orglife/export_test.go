package orglife

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/platform/secretbox"
	"github.com/werbot/werbot/internal/session/recstore"
)

// place is the object key of the export of a.
func place(a ExportArgs) string {
	return a.Org.String() + "/exports/" + a.ExportID.String() + "/export.tar.gz"
}

// TestExport: an export lies sealed in the storage of the installation and has
// every finished recording of A; its row, its manifest and the audit log say that
// it is complete, and B keeps what it has.
func TestExport(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	one, two := r.record(t, r.a, "fs", "first", "second"), r.record(t, r.a, "fs", "third")
	ofB := r.record(t, r.b, "fs", "of B")
	r.stateOfB = r.state(t, r.b)
	require.NoError(t, r.first(t))

	assert.Equal(t, "ready fs "+place(r.ofA)+" - 0 true", r.columns(t, r.ofA))
	assert.Equal(t, `system org_export.ready org_export {"complete": true, "skipped_recordings": 0}`, r.audited(t, r.ofA))
	assert.Equal(t, []string{"orgs/" + place(r.ofA)}, r.stored(t))
	m, files, stored := r.open(t, r.ofA)
	assert.True(t, m.Complete)
	assert.WithinDuration(t, time.Now(), m.CreatedAt, time.Minute)
	assert.GreaterOrEqual(t, m.SchemaVersion, int64(863))
	for name, want := range map[string]string{one.String() + "/00000000.gz": "first", one.String() + "/00000001.gz": "second", two.String() + "/00000000.gz": "third"} {
		assert.Equal(t, want, files["recordings/"+name])
	}
	assert.Contains(t, files["README.md"], "Their number: 1.", "the open session of the tenant")
	for name, text := range files {
		assert.NotContains(t, name+text, ofB.String())
	}
	for _, plain := range []string{"first", "manifest.json", r.a.Name, "\x1f\x8b\x08"} {
		assert.NotContains(t, string(stored), plain)
	}
	r.requireBUntouched(t)

	require.NoError(t, r.first(t), "a job that is run again has nothing to do")
	assert.Equal(t, 1, strings.Count(r.audited(t, r.ofA), "ready"))
	_, _, again := r.open(t, r.ofA)
	assert.Equal(t, stored, again)
}

// TestExportFails: an answer that says nothing about the recording fails the
// attempt, which is made again; after the last one the export has failed, with a
// code for its owner, and nothing of it is stored. A later start is another export.
func TestExportFails(t *testing.T) {
	t.Parallel()
	row := &pgconn.PgError{Severity: "ERROR", Code: "22P02", Message: `invalid input "secret of A"`}
	for name, c := range map[string]struct {
		err  error
		code string
	}{
		"database":         {fmt.Errorf("x: %w", row), "failed"},
		"storage is down":  {apperr.ErrUnavailable, "failed"},
		"storage refuses":  {coded{"AccessDenied"}, "AccessDenied"},
		"word of recstore": {coded{"not an S3 answer"}, "not an S3 answer"},
		"no code":          {coded{""}, "failed"},
		"row is there":     {apperr.ErrNotFound, "failed"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := newJobRig(t)
			bad := r.record(t, r.a, "fs", "bad", "bad")
			r.record(t, r.a, "fs", "good")
			r.rec.fail[bad] = c.err
			for attempt := 1; attempt < 5; attempt++ {
				err := r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, attempt)
				require.Error(t, err)
				require.NotErrorIs(t, err, river.JobCancel(nil))
				assert.NotContains(t, err.Error(), "secret of A")
				assert.Equal(t, "running fs "+place(r.ofA)+" - 0 -", r.columns(t, r.ofA))
				assert.Empty(t, r.stored(t), "no cut object")
			}
			assert.Empty(t, r.audited(t, r.ofA))
			err := r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 5)
			require.ErrorAs(t, err, new(*rivertype.JobCancelError))
			assert.Equal(t, "failed - - "+c.code+" 0 -", r.columns(t, r.ofA))
			assert.Equal(t, `system org_export.failed org_export {"code": "`+c.code+`"}`, r.audited(t, r.ofA))
			assert.NotContains(t, err.Error()+r.log.String(), "secret of A")
			assert.Empty(t, r.stored(t))
			r.requireBUntouched(t)

			r.rec.fail[bad] = nil
			require.NoError(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExport, 5))
			assert.Equal(t, "failed - - "+c.code+" 0 -", r.columns(t, r.ofA), "it is over")
			r.ofA = r.pending(t, r.a)
			require.NoError(t, r.first(t), "control: the recording can be read")
			assert.Contains(t, r.columns(t, r.ofA), "ready fs")
		})
	}
}

// coded is an error with a code, as session gives it.
type coded struct{ code string }

func (e coded) Error() string     { return "store: " + e.code }
func (e coded) ErrorCode() string { return e.code }

// TestExportTimeout: an export that needs longer than its time is not tried again.
func TestExportTimeout(t *testing.T) {
	// Not parallel: it sets a time limit that load can use up.
	r := newJobRig(t)
	slow := r.record(t, r.a, "fs", "slow")
	r.worker.timeout = time.Second
	r.rec.before = func(ctx context.Context, _ uuid.UUID) { <-ctx.Done() }
	require.ErrorAs(t, r.first(t), new(*rivertype.JobCancelError))
	assert.Equal(t, "failed - - too_slow 0 -", r.columns(t, r.ofA))
	assert.Empty(t, r.stored(t))
	r.requireBUntouched(t)

	r.rec.before = nil
	r.ofA, r.worker.timeout = r.pending(t, r.a), ExportTimeout
	require.NoError(t, r.first(t), "control")
	_, files, _ := r.open(t, r.ofA)
	assert.Contains(t, files, "recordings/"+slow.String()+"/manifest.json")
}

// TestFailureCode: the code is an S3 code or a word of a closed set.
func TestFailureCode(t *testing.T) {
	t.Parallel()
	for code, err := range map[string]error{
		"too_slow": errTooSlow, "timeout": coded{"timeout"}, "too_large": errTooLarge, "key_lost": secretbox.ErrUnknownKey, "NoSuchBucket": coded{"NoSuchBucket"}, "failed": errors.New("https://bucket.example.test"),
	} {
		assert.Equal(t, code, failureCode(fmt.Errorf("x: %w", err)))
	}
	assert.Equal(t, "too_large", failureCode(recstore.ErrTooLarge))
	assert.Equal(t, "key_lost", failureCode(orgkey.ErrNoKey))
	for _, err := range []error{errTooSlow, errTooLarge, recstore.ErrTooLarge} {
		assert.True(t, endsExport(fmt.Errorf("x: %w", err)))
	}
	assert.False(t, endsExport(coded{"SlowDown"}))
}

// TestExportRetries: the pauses grow to hours and go on where they were after a
// move to the other queue.
func TestExportRetries(t *testing.T) {
	t.Parallel()
	e := &Exports{}
	after := func(attempt, most int) time.Duration {
		at := e.NextRetry(&river.Job[ExportArgs]{JobRow: &rivertype.JobRow{Attempt: attempt, MaxAttempts: most}})
		return time.Until(at).Round(time.Minute)
	}
	most := ExportArgs{}.InsertOpts().MaxAttempts
	for i, want := range exportWaits {
		assert.Equal(t, want, after(i+1, most))
	}
	assert.Equal(t, after(3, most), after(1, most-2), "moved in its third attempt")
	assert.Equal(t, 3*time.Hour, after(5, 5), "River asks for a job that it rescues in its last attempt too")
	assert.Equal(t, time.Minute, after(1, 25))
	assert.Equal(t, 6*time.Hour+10*time.Minute, e.Timeout(nil))
}
