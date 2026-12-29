package orglife

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/orgstate"
	"github.com/werbot/werbot/internal/platform/principal"
)

// slowly is a client of the export of tn that has the head of the answer and no more of the
// archive than the buffers hold. Its caller reads the rest.
func (d *downloadRig) slowly(t *testing.T, tn principal.Principal, export ExportArgs) *http.Response {
	t.Helper()
	d.caller = tn
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(ctx, network, addr)
		if err == nil {
			err = conn.(*net.TCPConn).SetReadBuffer(32 << 10)
		}
		return conn, err
	}}}
	res, err := client.Get(d.url + "/api/exports/" + export.ExportID.String()) //nolint:noctx // the test ends it
	require.NoError(t, err)
	t.Cleanup(func() { _ = res.Body.Close() })
	require.Equal(t, http.StatusOK, res.StatusCode)
	return res
}

// TestDownloadEndsWhenBlocked: a download that goes on ends within 5 seconds after its
// organization is blocked, whether the client reads or not, and the client can tell that it
// has a part. Suspended and deleted, it goes on, and so does the download of B.
func TestDownloadEndsWhenBlocked(t *testing.T) {
	r := newJobRig(t)
	r.record(t, r.a, "fs", string(noise(7, 24<<20)))
	require.NoError(t, r.first(t))
	d := newDownloadRig(t, r)
	require.Equal(t, 2*time.Second, d.route.look, "two looks and the time of the second one are less than 5 s")
	set := func(state string) {
		t.Helper()
		r.exec(t, "UPDATE organization SET state = $2, purge_after = CASE $2 WHEN 'pending_deletion' THEN now() END WHERE id = $1", r.a.ID, state)
	}
	free := func() bool { return d.places(r.a.ID) == 0 }

	for _, state := range []string{orgstate.Suspended, orgstate.PendingDeletion} {
		res := d.slowly(t, cookie(r.a, principal.RoleOwner), r.ofA) //nolint:bodyclose // slowly closes it at the end of the test
		set(state)
		time.Sleep(2*d.route.look + 100*time.Millisecond) // two looks
		n, err := io.Copy(io.Discard, res.Body)
		require.NoError(t, err, state)
		assert.Equal(t, res.ContentLength, n, state)
		require.Eventually(t, free, 10*time.Second, 10*time.Millisecond)
	}
	set(orgstate.Active)

	for name, reads := range map[string]bool{"a client that reads slowly": true, "a client that does not read": false} {
		t.Run(name, func(t *testing.T) {
			res := d.slowly(t, cookie(r.a, principal.RoleOwner), r.ofA) //nolint:bodyclose // slowly closes it at the end of the test
			require.Equal(t, 1, d.places(r.a.ID))
			set(orgstate.Blocked)
			defer set(orgstate.Active)
			blocked, over := time.Now(), make(chan struct{})
			go func() {
				defer close(over)
				for err := error(nil); reads && err == nil; time.Sleep(20 * time.Millisecond) {
					_, err = io.CopyN(io.Discard, res.Body, 1<<10)
				}
			}()
			require.Eventually(t, free, 10*time.Second, 5*time.Millisecond)
			assert.Less(t, time.Since(blocked), 5*time.Second)
			assert.Contains(t, r.log.String(), refusedBlocked)
			<-over
			_, err := io.Copy(io.Discard, res.Body)
			require.Error(t, err, "it is not the whole archive")
		})
	}
	d.caller = cookie(r.a, principal.RoleOwner)
	d.whole(t)
}

// TestDownloadStateUnread: one look that fails does not end a download, two in a row do.
func TestDownloadStateUnread(t *testing.T) {
	r := newJobRig(t)
	require.NoError(t, r.first(t))
	d := newDownloadRig(t, r)
	d.route.look = 200 * time.Millisecond
	owner := dbtest.OwnerPool(t, r.pool)
	rename := func(from, to string) {
		t.Helper()
		_, err := owner.Exec(context.WithoutCancel(t.Context()), fmt.Sprintf("ALTER TABLE organization RENAME COLUMN %s TO %s", from, to))
		require.NoError(t, err)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 1500*time.Millisecond)
	defer cancel()
	require.NoError(t, d.route.untilBlocked(ctx, r.a.ID), "control: it only waits")
	require.Error(t, ctx.Err())

	rename("state", "state_away")
	defer rename("state_away", "state")
	start := time.Now()
	require.ErrorContains(t, d.route.untilBlocked(t.Context(), r.a.ID), "state of the organization")
	assert.GreaterOrEqual(t, time.Since(start), d.route.look-20*time.Millisecond, "the second look")
}

// hanging is a storage that sends nothing more until its context ends.
type hanging struct{ ctx context.Context }

func (h hanging) Read([]byte) (int, error) { <-h.ctx.Done(); return 0, h.ctx.Err() }

// TestDownloadEndsWhenStorageHangs: the block also ends a download that waits for the storage.
func TestDownloadEndsWhenStorageHangs(t *testing.T) {
	r := newJobRig(t)
	d := newDownloadRig(t, r)
	d.route.look = 50 * time.Millisecond
	r.exec(t, "UPDATE organization SET state = 'blocked' WHERE id = $1", r.a.ID)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	start := time.Now()
	_, err := d.route.copyWhileOpen(ctx, cancel, httptest.NewRecorder(), hanging{ctx}, r.a.ID)
	require.ErrorIs(t, err, orgstate.ErrBlocked)
	assert.Less(t, time.Since(start), 5*time.Second)
}
