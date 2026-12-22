package orglife

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/orglife/orgkey"
	"github.com/werbot/werbot/internal/platform/principal"
)

// big makes the export of A several segments long.
func (r *jobRig) big(t *testing.T) *downloadRig {
	t.Helper()
	r.record(t, r.a, "fs", string(noise(7, 3<<20)))
	require.NoError(t, r.first(t))
	d := newDownloadRig(t, r)
	d.whole(t)
	return d
}

// TestDownloadAborts: a stored export that ends early, was changed or is another
// one breaks the download off, so that no client takes the part for the whole. What
// is wrong in the first segment, and a key that is not the one of the export, gets
// an error and no file.
func TestDownloadAborts(t *testing.T) {
	const segment = segmentSize + segmentOverhead
	r := newJobRig(t)
	d := r.big(t)
	path := filepath.Join(r.files, "orgs", place(r.ofA))
	good, err := os.ReadFile(path) //nolint:gosec // G304: a file of the test
	require.NoError(t, err)
	require.Greater(t, len(good), 3*segment)
	aead, _, err := r.stores.keys.OpenAEAD(t.Context(), r.a.ID, orgkey.PurposeExport, r.ofA.ExportID)
	require.NoError(t, err)
	changed := func(at int) []byte {
		b := bytes.Clone(good)
		b[at] ^= 1
		return b
	}
	stored := func(t *testing.T, content []byte) {
		t.Helper()
		require.NoError(t, os.WriteFile(path, content, 0o600)) //nolint:gosec // G703: a file of the test
	}
	for name, content := range map[string][]byte{
		"damaged segment":          changed(segment + 100),
		"damaged end":              changed(len(good) - 1),
		"cut in a segment":         good[:2*segment+100],
		"cut after a segment":      good[:2*segment],
		"more behind the end":      append(bytes.Clone(good), 0),
		"another, shorter attempt": sealExport(t, aead, r.ofA.ExportID, noise(1, 2<<20)),
		"another, longer attempt":  sealExport(t, aead, r.ofA.ExportID, noise(1, 5<<20)),
	} {
		t.Run(name, func(t *testing.T) {
			stored(t, content)
			logged := strings.Count(r.log.String(), "download not finished")
			res := d.request(t, http.MethodGet, r.ofA.ExportID.String())
			assert.Equal(t, http.StatusOK, res.status)
			require.ErrorIs(t, res.readErr, io.ErrUnexpectedEOF)
			assert.Less(t, int64(len(res.body)), res.length)
			assert.Equal(t, logged+1, strings.Count(r.log.String(), "download not finished"))
		})
	}
	t.Run("over HTTP/2", func(t *testing.T) {
		stored(t, good[:2*segment])
		var h2 http.Protocols
		h2.SetUnencryptedHTTP2(true)
		client := &http.Client{Transport: &http.Transport{Protocols: &h2}}
		defer client.CloseIdleConnections()
		res, err := client.Get(d.url + "/api/exports/" + r.ofA.ExportID.String()) //nolint:noctx // the test ends it
		require.NoError(t, err)
		defer res.Body.Close()
		assert.Equal(t, 2, res.ProtoMajor)
		n, err := io.Copy(io.Discard, res.Body)
		require.Error(t, err)
		assert.Less(t, n, res.ContentLength)
	})
	audited := d.downloads(t)
	for name, c := range map[string]struct {
		content []byte
		text    string
	}{
		"damaged at once": {changed(100), "the stored export is damaged or missing\n"},
		"empty":           {nil, "the stored export is damaged or missing\n"},
	} {
		t.Run(name, func(t *testing.T) {
			stored(t, c.content)
			d.failed(t, http.StatusInternalServerError, c.text)
		})
	}
	t.Run("gone", func(t *testing.T) {
		require.NoError(t, os.Remove(path))
		d.failed(t, http.StatusInternalServerError, "the stored export is damaged or missing\n")
	})
	assert.Equal(t, audited, d.downloads(t), "no download began")
	stored(t, good)
	d.whole(t)
	audited = d.downloads(t)
	t.Run("lost key", func(t *testing.T) {
		r.exec(t, "DELETE FROM org_key WHERE org_id = $1", r.a.ID)
		r.stores.keys.Forget(r.a.ID)
		d.failed(t, http.StatusInternalServerError, "the data key of this export is lost\n")
		assert.Zero(t, one[int](t, r.rig, "SELECT count(*) FROM org_key WHERE org_id = $1", r.a.ID), "no new key")
	})
	t.Run("replaced key", func(t *testing.T) {
		_, _, err := r.stores.keys.Seal(t.Context(), r.a.ID, []byte("a new key"))
		require.NoError(t, err)
		d.failed(t, http.StatusInternalServerError, "the data key of this export is lost\n")
	})
	assert.Equal(t, audited, d.downloads(t))
	r.requireBUntouched(t)
}

// failed asks for the export of A and gets an error with text and no file.
func (d *downloadRig) failed(t *testing.T, status int, text string) {
	t.Helper()
	res := d.request(t, http.MethodGet, d.ofA.ExportID.String())
	require.NoError(t, res.readErr)
	assert.Equal(t, status, res.status)
	assert.Equal(t, text, string(res.body))
	assert.Empty(t, res.header.Get("Content-Disposition"))
}

// TestDownloadOwnBucket: an export in an own bucket arrives whole, although it is
// far longer than any other answer of such a bucket may be, and is read once. A
// bucket that breaks off breaks the download off; one that refuses, or that is not
// the one of the settings any more, gives an error.
func TestDownloadOwnBucket(t *testing.T) {
	r := newJobRig(t)
	kind := r.own(t)
	id := r.record(t, r.a, kind, string(noise(7, 3<<20)))
	require.NoError(t, r.firstOwn(t))
	d := newDownloadRig(t, r)
	asked := len(r.fake.Lines())
	_, files := d.whole(t)
	assert.Len(t, files["recordings/"+id.String()+"/00000000.gz"], 3<<20)
	assert.Len(t, r.fake.Lines(), asked+1)

	stored := r.fake.Find(place(r.ofA), "").Body
	answer := func(status, sent int) {
		r.fake.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("ETag", `"x"`)
			w.Header().Set("Content-Length", fmt.Sprint(len(stored)))
			w.WriteHeader(status)
			_, _ = w.Write(stored[:sent])
			panic(http.ErrAbortHandler)
		}
	}
	answer(http.StatusOK, 2<<20)
	res := d.request(t, http.MethodGet, r.ofA.ExportID.String())
	assert.Equal(t, http.StatusOK, res.status)
	require.ErrorIs(t, res.readErr, io.ErrUnexpectedEOF)
	assert.Less(t, int64(len(res.body)), res.length)
	audited := d.downloads(t)
	r.fake.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
		w.WriteHeader(http.StatusForbidden)
		return true
	}
	d.failed(t, http.StatusServiceUnavailable, "the export cannot be read now\n")
	r.fake.Intercept = nil
	r.set(t, r.a, newOwnFake(t).settings())
	d.failed(t, http.StatusServiceUnavailable, "the export cannot be read now\n")
	assert.Equal(t, audited, d.downloads(t))
	assert.NotContains(t, r.log.String(), testSecret)
	r.requireBUntouched(t)
}

// TestDownloadLimit: an organization has two downloads at once, others have their
// own. A client that takes nothing loses its place, a slow one does not.
func TestDownloadLimit(t *testing.T) {
	r := newJobRig(t)
	r.record(t, r.a, "fs", string(noise(7, 24<<20))) // more than the buffers of two sockets
	require.NoError(t, r.first(t))
	require.NoError(t, r.work(t.Context(), r.worker, r.ofB, "org_export", 1))
	d := newDownloadRig(t, r)
	var open []*http.Response
	for range maxDownloads {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, d.url+"/api/exports/"+r.ofA.ExportID.String(), nil)
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		require.Equal(t, http.StatusOK, res.StatusCode)
		open = append(open, res) //nolint:bodyclose // the defer above closes it
	}
	res := d.request(t, http.MethodGet, r.ofA.ExportID.String())
	require.NoError(t, res.readErr)
	assert.Equal(t, http.StatusServiceUnavailable, res.status)
	assert.Equal(t, "5", res.header.Get("Retry-After"))
	assert.Equal(t, "too many downloads at once, try again\n", string(res.body))
	d.caller = cookie(r.b, principal.RoleOwner)
	res = d.request(t, http.MethodGet, r.ofB.ExportID.String())
	require.NoError(t, res.readErr)
	assert.Equal(t, http.StatusOK, res.status, "the other organization")

	d.caller = cookie(r.a, principal.RoleOwner)
	n, err := io.Copy(io.Discard, open[0].Body)
	require.NoError(t, err)
	assert.Equal(t, open[0].ContentLength, n)
	require.Eventually(t, func() bool { return d.places(r.a.ID) == maxDownloads-1 }, 10*time.Second, 10*time.Millisecond)
	d.whole(t)
	_ = open[1].Body.Close()
	require.Eventually(t, func() bool { return d.places(r.a.ID) == 0 }, 10*time.Second, 10*time.Millisecond)
	assert.Empty(t, d.route.active)
}

func (d *downloadRig) places(org uuid.UUID) int {
	d.route.mu.Lock()
	defer d.route.mu.Unlock()
	return d.route.active[org]
}

// TestDownloadIdle: a client that takes nothing for the idle time is cut off. One
// that takes a little again and again is not, however long the whole takes, and its
// connection can be used again.
func TestDownloadIdle(t *testing.T) {
	r := newJobRig(t)
	r.record(t, r.a, "fs", string(noise(7, 24<<20)))
	require.NoError(t, r.first(t))
	d := newDownloadRig(t, r)
	d.route.idle = 300 * time.Millisecond
	dial := func(ctx context.Context) net.Conn {
		conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", d.url[len("http://"):])
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.(*net.TCPConn).SetReadBuffer(32<<10))
		return conn
	}
	_, err := fmt.Fprintf(dial(t.Context()), "GET /api/exports/%s HTTP/1.1\r\nHost: x\r\n\r\n", r.ofA.ExportID)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return d.places(r.a.ID) == 1 }, 10*time.Second, time.Millisecond)
	require.Eventually(t, func() bool { return d.places(r.a.ID) == 0 }, 10*time.Second, 10*time.Millisecond)
	assert.Contains(t, r.log.String(), "download not finished")

	dials := 0
	client := &http.Client{Transport: &http.Transport{MaxConnsPerHost: 1, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		dials++
		return dial(ctx), nil
	}}}
	defer client.CloseIdleConnections()
	res, err := client.Get(d.url + "/api/exports/" + r.ofA.ExportID.String()) //nolint:noctx // the test ends it
	require.NoError(t, err)
	defer res.Body.Close()
	var n int64
	for err == nil {
		var m int64
		m, err = io.CopyN(io.Discard, res.Body, 4<<20)
		n += m
		time.Sleep(100 * time.Millisecond) // the pace of the client, less than idle
	}
	require.ErrorIs(t, err, io.EOF)
	assert.Equal(t, res.ContentLength, n)
	time.Sleep(2 * d.route.idle)                                         // the deadline of the last write must be gone
	other, err := client.Get(d.url + "/api/exports/" + uuid.NewString()) //nolint:noctx // the test ends it
	require.NoError(t, err)
	defer other.Body.Close()
	assert.Equal(t, http.StatusNotFound, other.StatusCode)
	assert.Equal(t, 1, dials, "one connection for both")
}
