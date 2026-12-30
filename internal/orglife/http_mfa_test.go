package orglife

import (
	"io"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/principal"
)

// TestDownloadNeedsFreshMFA: each request needs a fresh second factor. Without one
// it opens nothing, leaves no audit event, takes no place and does not tell
// whether there is such an export. A download that runs goes on to its end.
func TestDownloadNeedsFreshMFA(t *testing.T) {
	r := newJobRig(t)
	r.record(t, r.a, "fs", string(noise(7, 24<<20))) // more than the buffers of two sockets
	require.NoError(t, r.first(t))
	count := openCount{r.install, &atomic.Int32{}, &atomic.Int32{}}
	r.stores.install = count
	d := newDownloadRig(t, r)
	export := r.ofA.ExportID.String()
	refused := func(name, method, id string, headers ...[2]string) {
		t.Helper()
		opened, events, places := count.got.Load(), d.downloads(t), d.places(r.a.ID)
		res := d.request(t, method, id, headers...)
		require.NoError(t, res.readErr)
		assert.Equal(t, http.StatusForbidden, res.status, name)
		if method == http.MethodGet {
			assert.Equal(t, "mfa required: confirm your second factor and download again\n", string(res.body), name)
		}
		assert.Empty(t, res.header.Get("Content-Disposition"), name)
		assert.Equal(t, opened, count.got.Load(), name)
		assert.Equal(t, events, d.downloads(t), name)
		assert.Equal(t, places, d.places(r.a.ID), name)
	}

	d.stale.Store(true)
	refused("old factor", http.MethodGet, export)
	refused("HEAD", http.MethodHead, export)
	refused("unknown export", http.MethodGet, uuid.NewString())
	refused("export of the other", http.MethodGet, r.b.Export.String())
	d.caller = cookie(r.a, principal.RoleAdmin)
	assert.Equal(t, "only an owner can download an export, in the browser\n", string(d.request(t, http.MethodGet, export).body), "the role comes first")
	d.caller = cookie(r.a, principal.RoleOwner)
	require.Empty(t, d.downloads(t))

	d.stale.Store(false)
	assert.Equal(t, http.StatusOK, d.request(t, http.MethodHead, export).status)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, d.url+"/api/exports/"+export, nil)
	require.NoError(t, err)
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	require.Equal(t, http.StatusOK, res.StatusCode)
	d.stale.Store(true)
	require.Equal(t, 1, d.places(r.a.ID), "control: it still runs")
	refused("again", http.MethodGet, export)
	refused("the rest of it", http.MethodGet, export, [2]string{"Range", "bytes=1000-"})
	n, err := io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	assert.Equal(t, res.ContentLength, n, "the one that ran is whole")
}
