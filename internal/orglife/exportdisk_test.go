package orglife

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/riverqueue/river/rivertype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/recstore"
	"github.com/werbot/werbot/internal/session/recstore/fakes3"
)

// logFull is the line for the operator about a full disk.
const logFull = "the disk of this server is full"

// fullFile is a temporary file on a disk that takes left more bytes.
type fullFile struct {
	tempFile
	left int
	err  error
}

func (f *fullFile) Write(p []byte) (int, error) {
	n, err := f.tempFile.Write(p[:min(f.left, len(p))])
	if f.left -= n; err == nil && n < len(p) {
		err = &fs.PathError{Op: "write", Path: "/data/werbot-export-1", Err: f.err}
	}
	return n, err
}

// fullStore is a storage of files on a disk that is full after left bytes of an
// object: the file store fails in the same place when its write does.
type fullStore struct {
	installBucket
	left int64
	err  error
	full chan<- struct{} // closed then; nil: nobody wants to know
}

func (s fullStore) WithPrefix(prefix string) recstore.Bucket {
	s.installBucket = s.installBucket.WithPrefix(prefix)
	return s
}

func (s fullStore) PutObject(ctx context.Context, key string, r io.Reader) (int64, error) {
	size, err := s.installBucket.PutObject(ctx, key, io.MultiReader(io.LimitReader(r, s.left), failingReader{s.err}))
	if s.full != nil {
		close(s.full)
	}
	return size, err
}

type failingReader struct{ err error }

func (r failingReader) Read([]byte) (int, error) { return 0, r.err }

// requireDiskFull runs the first attempt of the export of A, which must be the last
// one, and wants nothing of it to be left while older is as it was.
func (r *jobRig) requireDiskFull(t *testing.T, a, older ExportArgs, queue string) {
	t.Helper()
	before := r.columns(t, older)
	require.ErrorAs(t, r.work(t.Context(), r.worker, a, queue, 1), new(*rivertype.JobCancelError))
	assert.Equal(t, "failed - - disk_full 0 -", r.columns(t, a))
	assert.Equal(t, `system org_export.failed org_export {"code": "disk_full"}`, r.audited(t, a))
	assert.Equal(t, before, r.columns(t, older))
	r.open(t, older)
	assert.Contains(t, r.log.String(), logFull)
	assert.Contains(t, r.log.String(), "directory="+r.dataDir)
	assert.NoDirExists(t, filepath.Join(r.files, "orgs", a.Org.String(), "exports", a.ExportID.String()))
}

// fullAt makes the nth temporary file of the next attempt take left bytes and then
// fail with err, or not begin when left is negative. It returns the counter.
func (r *jobRig) fullAt(nth, left int, err error) (n *int) {
	n = new(int)
	r.worker.temp = func(dir string) (tempFile, error) {
		if *n++; *n != nth {
			return namelessFile(dir)
		}
		if left < 0 {
			return nil, fmt.Errorf("orglife: archive: %w", &fs.PathError{Op: "open", Path: dir, Err: err})
		}
		f, tmpErr := namelessFile(dir)
		return &fullFile{f, left, err}, tmpErr
	}
	return n
}

// fullAfterChunks is fullAt that counts from the first chunks of a recording on.
func (r *jobRig) fullAfterChunks(nth, left int, err error) {
	n := r.fullAt(nth, left, err)
	*n = -1000 // no table is the nth
	r.during(func(context.Context) { *n = 0 })
}

// TestExportDiskFull: when the disk of the server is full, whichever file of the
// export meets it, the export has failed after one attempt, nothing of it is left
// and the older one can still be downloaded. The next export works when there is
// space again.
func TestExportDiskFull(t *testing.T) {
	t.Parallel()
	file := func(nth, left int) func(*jobRig, error) {
		return func(r *jobRig, err error) { r.fullAt(nth, left, err) }
	}
	recordingFile := func(nth, left int) func(*jobRig, error) {
		return func(r *jobRig, err error) { r.fullAfterChunks(nth, left, err) }
	}
	store := func(left int64) func(*jobRig, error) {
		return func(r *jobRig, err error) {
			r.stores.install = fullStore{installBucket: r.install, left: left, err: fmt.Errorf("write: %w", err)}
		}
	}
	for name, fill := range map[string]func(*jobRig, error){
		"file of events cannot begin": file(1, -1),
		"file of events":              file(1, 10),
		"file of a table":             file(5, 10),
		"manifest of a recording":     recordingFile(1, 0),
		"README.md":                   recordingFile(2, 100),
		"manifest.json":               recordingFile(3, 100),
		"archive, first byte":         store(0),
		"archive":                     store(2 << 20),
	} {
		for _, full := range []syscall.Errno{syscall.ENOSPC, syscall.EDQUOT} {
			t.Run(fmt.Sprint(name, " ", int(full)), func(t *testing.T) {
				t.Parallel()
				r := newJobRig(t)
				r.record(t, r.a, "fs", string(noise(7, 3<<20)), "second")
				require.NoError(t, r.first(t))
				older := r.ofA
				a := r.pending(t, r.a)
				fill(r, full)
				r.requireDiskFull(t, a, older, jobs.QueueOrgExport)
				r.requireBUntouched(t)
				assert.Equal(t, []string{"orgs/" + place(older)}, r.stored(t))

				r.worker.temp, r.rec.before, r.stores.install = namelessFile, nil, r.install
				a = r.pending(t, r.a)
				require.NoError(t, r.work(t.Context(), r.worker, a, jobs.QueueOrgExport, 1), "control")
				r.open(t, a)
			})
		}
	}
	t.Run("chunks of a recording, export to a bucket", func(t *testing.T) {
		t.Parallel()
		r := newJobRig(t)
		kind := r.own(t)
		r.record(t, r.a, kind, string(noise(7, 33<<20))) // over one part
		id := r.record(t, r.a, kind, "x")
		r.exec(t, "UPDATE session SET started_at = now() WHERE id = $1", id)
		require.NoError(t, r.firstOwn(t))
		older, a := r.ofA, r.pending(t, r.a)
		objects := r.fake.Count("")
		r.fullAfterChunks(2, 0, syscall.ENOSPC) // after the manifest of the first recording
		r.requireDiskFull(t, a, older, jobs.QueueOrgExportOwn)
		assert.Equal(t, objects, r.fake.Count(""))
		assert.Zero(t, r.fake.Uploads(), "no part stays")
	})
}

// TestExportStopsWithItsUpload: once the storage took the last byte that it can,
// the export reads and writes nothing more, since that would only fill the disk.
func TestExportStopsWithItsUpload(t *testing.T) {
	t.Parallel()
	r := newJobRig(t)
	id := r.record(t, r.a, "fs", "x")
	full := make(chan struct{})
	r.stores.install = fullStore{installBucket: r.install, err: syscall.ENOSPC, full: full}
	r.rec.before = func(ctx context.Context, of uuid.UUID) {
		assert.Equal(t, id, of)
		<-full
		<-ctx.Done() // hangs here, when nothing stops the export
	}
	require.ErrorAs(t, r.first(t), new(*rivertype.JobCancelError))
	assert.Equal(t, "failed - - disk_full 0 -", r.columns(t, r.ofA))
	r.requireBUntouched(t)
}

// TestExportStorageFull: a bucket without space is not the disk of the server. The
// owner gets the code of the bucket, after all attempts.
func TestExportStorageFull(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		status int
		code   string
	}{{http.StatusInsufficientStorage, "InsufficientStorage"}, {http.StatusForbidden, "QuotaExceeded"}} {
		t.Run(c.code, func(t *testing.T) {
			t.Parallel()
			r := newJobRig(t)
			r.record(t, r.a, r.own(t), "x")
			r.fake.Intercept = func(w http.ResponseWriter, q *http.Request) bool {
				if q.Method != http.MethodPut {
					return false
				}
				w.Header().Set("X-Amz-Request-Id", "1")
				fakes3.Error(w, c.status, c.code)
				return true
			}
			err := r.firstOwn(t)
			require.Error(t, err)
			require.NotErrorAs(t, err, new(*rivertype.JobCancelError), "tried again")
			require.ErrorAs(t, r.work(t.Context(), r.worker, r.ofA, jobs.QueueOrgExportOwn, 5), new(*rivertype.JobCancelError))
			assert.Equal(t, "failed - - "+c.code+" 0 -", r.columns(t, r.ofA))
			assert.NotContains(t, r.log.String(), logFull)
			r.requireBUntouched(t)
		})
	}
}

// TestDiskFullCode: only an error of the disk of the server is disk_full.
func TestDiskFullCode(t *testing.T) {
	t.Parallel()
	for _, err := range []error{syscall.ENOSPC, syscall.EDQUOT, &fs.PathError{Op: "write", Path: "x", Err: syscall.ENOSPC}} {
		err = errors.Join(errors.New("x"), fmt.Errorf("x: %w", err))
		assert.Equal(t, "disk_full", failureCode(err))
		assert.True(t, endsExport(err))
	}
	for _, err := range []error{syscall.EIO, syscall.EFBIG, coded{"InsufficientStorage"}} {
		assert.NotEqual(t, "disk_full", failureCode(err))
		assert.False(t, endsExport(err))
	}
}

// TestExportPauseAfterDiskFull: after an export that filled the disk of the server the
// organization waits for an hour from its start, and only that one. Any other
// failure, and one of another organization, lets the next export start at once.
func TestExportPauseAfterDiskFull(t *testing.T) {
	t.Parallel()
	r, h := newStartRig(t)
	x, err := start(owner(t, r.a), h)
	require.NoError(t, err)
	full := ExportArgs{Org: r.a.ID, ExportID: uuid.MustParse(x.GetId())}
	r.stores.install = fullStore{installBucket: r.install, err: syscall.ENOSPC}
	require.ErrorAs(t, r.work(t.Context(), r.worker, full, jobs.QueueOrgExport, 1), new(*rivertype.JobCancelError))
	require.Equal(t, "failed - - disk_full 0 -", r.columns(t, full))

	next := x.GetCreatedAt().AsTime().Add(time.Hour + time.Second).Truncate(time.Second).Format(time.RFC3339)
	_, err = start(owner(t, r.a), h)
	require.EqualError(t, err, "resource_exhausted: next export possible at "+next+": too many requests")
	assert.Equal(t, "1 1 1", r.started(t))
	r.requireBUntouched(t)
	r.exec(t, "UPDATE org_export SET status = 'failed', failure_code = 'AccessDenied' WHERE id = $1", r.ofB.ExportID)
	_, err = start(owner(t, r.b), h)
	require.NoError(t, err, "B does not wait")

	r.exec(t, "UPDATE org_export SET created_at = now() - interval '59 minutes' WHERE id = $1", full.ExportID)
	_, err = start(owner(t, r.a), h)
	assert.Equal(t, connect.CodeResourceExhausted, connect.CodeOf(err))
	r.exec(t, "UPDATE org_export SET created_at = now() - interval '1 hour' WHERE id = $1", full.ExportID)
	x, err = start(owner(t, r.a), h)
	require.NoError(t, err, "an hour later")
	r.exec(t, "UPDATE org_export SET status = 'failed', failure_code = 'AccessDenied' WHERE id = $1", x.GetId())
	_, err = start(owner(t, r.a), h)
	require.NoError(t, err, "another failure")
}
