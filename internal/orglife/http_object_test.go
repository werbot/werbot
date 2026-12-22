package orglife

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/session/recstore"
)

// TestReadyExportSize: the size that a download promises is that of the archive,
// also when the archive ends with a segment.
func TestReadyExportSize(t *testing.T) {
	for _, n := range []int{0, 1, segmentSize - 1, segmentSize, segmentSize + 1, 2 * segmentSize, 3*segmentSize - 1, 3 * segmentSize} {
		stored := sealExport(t, exportAEAD(t, 1), exportOfA, make([]byte, n))
		assert.EqualValues(t, n, readyExport{bytes: int64(len(stored))}.size(), "%d stored bytes", len(stored))
	}
}

// openCount is a storage that counts the objects its readers got and have not
// closed.
type openCount struct {
	recstore.Bucket
	got, open *atomic.Int32
}

func (c openCount) WithPrefix(prefix string) recstore.Bucket {
	return openCount{c.Bucket.WithPrefix(prefix), c.got, c.open}
}

func (c openCount) GetObject(ctx context.Context, key string) (io.ReadCloser, error) {
	rc, err := c.Bucket.GetObject(ctx, key)
	if err != nil {
		return nil, err
	}
	c.got.Add(1)
	c.open.Add(1)
	return countedObject{rc, c.open}, nil
}

type countedObject struct {
	io.ReadCloser
	open *atomic.Int32
}

func (o countedObject) Close() error {
	o.open.Add(-1)
	return o.ReadCloser.Close()
}

// TestDownloadClosesObject: whatever ends a download, the stored object is closed,
// once. HEAD opens none.
func TestDownloadClosesObject(t *testing.T) {
	r := newJobRig(t)
	r.record(t, r.a, "fs", string(noise(7, 24<<20))) // more than the buffers of two sockets
	require.NoError(t, r.first(t))
	count := openCount{r.install, &atomic.Int32{}, &atomic.Int32{}}
	r.stores.install = count
	d := newDownloadRig(t, r)
	id, path := r.ofA.ExportID.String(), filepath.Join(r.files, "orgs", place(r.ofA))
	good, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test
	require.NoError(t, err)
	damaged := func(at int) {
		b := bytes.Clone(good)
		b[at] ^= 1
		require.NoError(t, os.WriteFile(path, b, 0o600)) //nolint:gosec // G703: a file of the test
	}
	for _, c := range []struct {
		name string
		got  int32
		do   func(t *testing.T)
	}{
		{"HEAD", 0, func(t *testing.T) { assert.Equal(t, http.StatusOK, d.request(t, http.MethodHead, id).status) }},
		{"whole", 1, func(t *testing.T) { d.whole(t) }},
		{"client gone", 1, func(t *testing.T) {
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, d.url+"/api/exports/"+id, nil)
			require.NoError(t, err)
			res, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			defer res.Body.Close()
			assert.EqualValues(t, 1, count.open.Load(), "control: it is open while the client reads")
		}},
		{"broken transfer", 1, func(t *testing.T) {
			damaged(2 * segmentSize)
			require.ErrorIs(t, d.request(t, http.MethodGet, id).readErr, io.ErrUnexpectedEOF)
		}},
		{"error before the first byte", 1, func(t *testing.T) {
			damaged(100)
			d.failed(t, http.StatusInternalServerError, "the stored export is damaged or missing\n")
		}},
		{"no audit event", 1, func(t *testing.T) {
			require.NoError(t, os.WriteFile(path, good, 0o600)) //nolint:gosec // G703: a file of the test
			r.ddl(t, "ALTER TABLE audit_event ADD CONSTRAINT refused CHECK (action <> 'org_export.download') NOT VALID")
			d.failed(t, http.StatusServiceUnavailable, "the export cannot be read now\n")
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := count.got.Load()
			c.do(t)
			require.Eventually(t, func() bool { return d.places(r.a.ID) == 0 }, 10*time.Second, 10*time.Millisecond)
			assert.Equal(t, c.got, count.got.Load()-before, "objects it opened")
			assert.Zero(t, count.open.Load(), "objects it left open")
		})
	}
}
