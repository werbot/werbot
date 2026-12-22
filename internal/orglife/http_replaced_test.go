package orglife

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/jobs"
	"github.com/werbot/werbot/internal/session/recstore"
)

// replacedWhileRead begins a download of the export of A, reads a little of it,
// replaces the export and deletes its object as the purges do. It returns the
// length that the download promised, the bytes that came and the error that the
// client got.
func (d *downloadRig) replacedWhileRead(t *testing.T, r *replaceRig, old ExportArgs) (length, n int64, err error) {
	t.Helper()
	url := d.url + "/api/exports/" + old.ExportID.String()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, url, nil)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	begun, err := io.CopyN(io.Discard, res.Body, 1<<20)
	require.NoError(t, err)
	r.next(t, 0)
	r.purge(t)
	r.purgeOwn(t, r.a)
	require.Equal(t, "expired", r.row(t, old), "its object is deleted")
	assert.Equal(t, http.StatusNotFound, d.request(t, http.MethodGet, old.ExportID.String()).status, "no new download")
	n, err = io.Copy(io.Discard, res.Body)
	return res.ContentLength, begun + n, err
}

// bigReplaceRig has one recording more, larger than the buffers of two sockets.
func bigReplaceRig(t *testing.T) *replaceRig {
	t.Helper()
	r := newReplaceRig(t)
	r.record(t, r.a, "fs", string(noise(7, 24<<20)))
	return r
}

// TestDownloadOfReplacedExport: a download that runs while its export is replaced
// and deleted ends whole in the file store, which keeps an open file. From a bucket
// it ends whole or with an error, whichever way the bucket ends its answer.
func TestDownloadOfReplacedExport(t *testing.T) {
	t.Parallel()
	t.Run("file store", func(t *testing.T) {
		t.Parallel()
		r := bigReplaceRig(t)
		old := r.next(t, 0)
		length, n, err := newDownloadRig(t, r.jobRig).replacedWhileRead(t, r, old)
		require.NoError(t, err)
		assert.Equal(t, length, n)
		assert.NotContains(t, strings.Join(r.stored(t), " "), old.ExportID.String())
	})
	for name, c := range map[string]struct {
		length, whole bool // the bucket says how long the answer is, and sends all of it
	}{
		"bucket goes on":                  {true, true},
		"bucket breaks off":               {true, false},
		"bucket ends as if that were all": {false, false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := bigReplaceRig(t)
			r.own(t)
			r.queue = jobs.QueueOrgExportOwn
			old := r.next(t, 0)
			body := r.fake.Find(place(old), "").Body
			deleted := make(chan struct{})
			r.fake.Intercept = func(w http.ResponseWriter, q *http.Request) bool {
				if q.Method != http.MethodGet || !strings.HasSuffix(q.URL.Path, place(old)) {
					return false
				}
				w.Header().Set("ETag", `"x"`)
				if c.length {
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
				}
				const half = 8*(segmentSize+segmentOverhead) + 100
				_, _ = w.Write(body[:half])
				w.(http.Flusher).Flush()
				<-deleted
				if c.whole {
					_, _ = w.Write(body[half:])
				} else if c.length {
					panic(http.ErrAbortHandler)
				}
				return true
			}
			d := newDownloadRig(t, r.jobRig)
			go func() {
				defer close(deleted)
				assert.Eventually(t, func() bool { return r.fake.Find(place(old), "") == nil }, time.Minute, 10*time.Millisecond)
			}()
			length, n, err := d.replacedWhileRead(t, r, old)
			if c.whole {
				require.NoError(t, err)
				assert.Equal(t, length, n)
				return
			}
			require.ErrorIs(t, err, io.ErrUnexpectedEOF)
			assert.Less(t, n, length)
		})
	}
}

// goneStore is a storage from which the object goes when a reader asks for it.
type goneStore struct {
	installBucket
	gone func()
}

func (s goneStore) WithPrefix(prefix string) recstore.Bucket {
	return goneStore{s.installBucket.WithPrefix(prefix), s.gone}
}

func (s goneStore) GetObject(ctx context.Context, key string) (io.ReadCloser, error) {
	s.gone()
	return s.installBucket.GetObject(ctx, key)
}

// TestDownloadJustReplaced: a request that found the export just before it was
// replaced and deleted is told that it is not there, not that it is damaged, and so is
// HEAD after it. An object that is missing while its export is ready is an error.
func TestDownloadJustReplaced(t *testing.T) {
	t.Parallel()
	r := newReplaceRig(t)
	old := r.next(t, 0)
	d := newDownloadRig(t, r.jobRig)
	assert.Equal(t, http.StatusOK, d.request(t, http.MethodHead, old.ExportID.String()).status, "control")
	last := make(chan ExportArgs, 1)
	r.stores.install = goneStore{r.install, func() {
		r.stores.install = r.install
		last <- r.next(t, 0)
		r.purge(t)
	}}
	res := d.request(t, http.MethodGet, old.ExportID.String())
	assert.Equal(t, http.StatusNotFound, res.status)
	assert.Equal(t, "404 page not found\n", string(res.body))
	assert.Equal(t, http.StatusNotFound, d.request(t, http.MethodHead, old.ExportID.String()).status)
	assert.NotContains(t, r.log.String(), "level=ERROR")

	ready := <-last
	_, _, err := r.install.WithPrefix(sealedPrefix).DeletePrefix(t.Context(), exportPrefix(ready))
	require.NoError(t, err)
	res = d.request(t, http.MethodGet, ready.ExportID.String())
	assert.Equal(t, http.StatusInternalServerError, res.status)
	assert.Equal(t, "the stored export is damaged or missing\n", string(res.body))
	assert.Contains(t, r.log.String(), "level=ERROR")
	assert.Empty(t, d.downloads(t))
}
