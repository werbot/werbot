package orglife

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/werbot/werbot/internal/platform/apperr"
	"github.com/werbot/werbot/internal/platform/db/dbtest"
	"github.com/werbot/werbot/internal/platform/httpserver"
	"github.com/werbot/werbot/internal/platform/principal"
)

// downloadRig is a jobRig with the server of the download. A has a ready export.
type downloadRig struct {
	*jobRig
	url      string
	route    *exportDownload
	stale    atomic.Bool                                     // the second factor of the caller got old
	caller   principal.Principal                             // of the next request; the zero one: nobody
	response func(w http.ResponseWriter) http.ResponseWriter // wraps the answer; nil: not
}

func newDownloadRig(t *testing.T, r *jobRig) *downloadRig {
	t.Helper()
	d := &downloadRig{jobRig: r, caller: cookie(r.a, principal.RoleOwner)}
	d.route = NewExportDownload(r.pool, r.stores, d.freshMFA, slog.New(slog.NewTextHandler(r.log, nil))).(*exportDownload)
	mux := http.NewServeMux()
	mux.Handle("GET /api/exports/{id}", d.route)
	srv := httptest.NewUnstartedServer(nil)
	srv.Config = httpserver.New("", http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if d.caller != (principal.Principal{}) {
			q = q.WithContext(principal.With(q.Context(), d.caller))
		}
		if d.response != nil {
			w = d.response(w)
		}
		mux.ServeHTTP(w, q)
	}))
	srv.Start()
	t.Cleanup(srv.Close)
	d.url = srv.URL
	return d
}

// freshMFA stands for identity.CheckFreshMFA; test/tenancy tests the real one.
func (d *downloadRig) freshMFA(context.Context) error {
	if d.stale.Load() {
		return apperr.ErrPermissionDenied
	}
	return nil
}

func cookie(tn dbtest.Tenant, role string) principal.Principal {
	user := map[string]uuid.UUID{principal.RoleOwner: tn.Owner, principal.RoleAdmin: tn.Admin, principal.RoleMember: tn.Member}[role]
	return principal.Principal{OrgID: tn.ID, UserID: user, Role: role, AuthMethod: principal.AuthMethodCookie}
}

// answer is what a client got: readErr is the error while it read the body.
type answer struct {
	status  int
	header  http.Header
	length  int64 // by the header
	body    []byte
	readErr error
}

func (d *downloadRig) request(t *testing.T, method, id string, headers ...[2]string) answer {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, d.url+"/api/exports/"+id, nil)
	require.NoError(t, err)
	for _, h := range headers {
		req.Header.Set(h[0], h[1])
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	return answer{res.StatusCode, res.Header, res.ContentLength, body, err}
}

// downloads are the org_export.download events of A.
func (d *downloadRig) downloads(t testing.TB) string {
	t.Helper()
	return one[string](t, d.rig, `SELECT coalesce(string_agg(concat_ws(' ', actor_kind, actor_user_id, target_type, target_id, data), '; ' ORDER BY id), '')
		FROM audit_event WHERE org_id = $1 AND action = 'org_export.download'`, d.a.ID)
}

// whole asks for the export of A, which must arrive whole, and returns its files.
func (d *downloadRig) whole(t *testing.T) (ExportManifest, map[string]string) {
	t.Helper()
	res := d.request(t, http.MethodGet, d.ofA.ExportID.String())
	require.NoError(t, res.readErr)
	require.Equal(t, http.StatusOK, res.status, "%s", res.body)
	assert.EqualValues(t, len(res.body), res.length)
	_, files := unpacked(t, bytes.NewReader(res.body))
	return verifiedManifest(t, files), files
}

// TestDownloadExport: the owner gets the archive as a tar.gz and the audit log says
// so. Nobody else gets a byte, and what cannot be downloaded looks as if it were
// not there.
func TestDownloadExport(t *testing.T) {
	r := newJobRig(t)
	id := r.record(t, r.a, "fs", "first", "second")
	require.NoError(t, r.first(t))
	d := newDownloadRig(t, r)
	export := r.ofA.ExportID.String()

	res := d.request(t, http.MethodGet, export)
	require.NoError(t, res.readErr)
	require.Equal(t, http.StatusOK, res.status, "%s", res.body)
	created := one[time.Time](t, r.rig, "SELECT created_at FROM org_export WHERE id = $1", r.ofA.ExportID)
	for header, want := range map[string]string{
		"Content-Type": "application/gzip", "Cache-Control": "no-store", "X-Content-Type-Options": "nosniff", "Accept-Ranges": "none",
		"Content-Disposition": `attachment; filename="werbot-export-` + created.UTC().Format("2006-01-02") + `.tar.gz"`,
		"Content-Length":      fmt.Sprint(len(res.body)),
	} {
		assert.Equal(t, want, res.header.Get(header), header)
	}
	_, files := unpacked(t, bytes.NewReader(res.body))
	assert.True(t, verifiedManifest(t, files).Complete)
	assert.Equal(t, "second", files["recordings/"+id.String()+"/00000001.gz"])
	size := one[int](t, r.rig, "SELECT bytes FROM org_export WHERE id = $1", r.ofA.ExportID)
	event := fmt.Sprintf(`user %s org_export %s {"bytes": %d, "complete": true, "skipped_recordings": 0}`, r.a.Owner, export, size)
	assert.Equal(t, event, d.downloads(t))

	refused := func(name string, status int, id string) {
		t.Helper()
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			res := d.request(t, method, id)
			require.NoError(t, res.readErr)
			assert.Equal(t, status, res.status, "%s %s", method, name)
			assert.Empty(t, res.header.Get("Content-Disposition"), name)
			if status == http.StatusNotFound && method == http.MethodGet {
				assert.Equal(t, "404 page not found\n", string(res.body), name)
			}
		}
		assert.Equal(t, event, d.downloads(t), name)
	}
	bearer := cookie(r.a, principal.RoleOwner)
	bearer.AuthMethod = principal.AuthMethodOAuth
	for name, p := range map[string]principal.Principal{"token of the owner": bearer, "admin": cookie(r.a, principal.RoleAdmin),
		"member": cookie(r.a, principal.RoleMember), "admin of the other": cookie(r.b, principal.RoleAdmin)} {
		d.caller = p
		refused(name, http.StatusForbidden, export)
	}
	d.caller = principal.Principal{}
	refused("nobody", http.StatusUnauthorized, export)
	d.caller = cookie(r.b, principal.RoleOwner)
	refused("owner of the other", http.StatusNotFound, export)
	d.caller = cookie(r.a, principal.RoleOwner)
	refused("export of the other", http.StatusNotFound, r.b.Export.String())
	refused("unknown", http.StatusNotFound, uuid.NewString())
	refused("no id", http.StatusNotFound, "x")
	for _, sql := range []string{"status = 'pending'", "status = 'running'", "status = 'expired'", "status = 'failed', failure_code = 'timeout'", "expires_at = now()"} {
		r.exec(t, "UPDATE org_export SET "+sql+" WHERE id = $1", r.ofA.ExportID)
		refused(sql, http.StatusNotFound, export)
		r.exec(t, "UPDATE org_export SET status = 'ready', failure_code = NULL, expires_at = now() + interval '1 minute' WHERE id = $1", r.ofA.ExportID)
	}
	d.whole(t)
	r.requireBUntouched(t)
}

// TestDownloadIncomplete: the audit log calls the download of an export with
// skipped recordings not complete.
func TestDownloadIncomplete(t *testing.T) {
	r := newJobRig(t)
	r.record(t, r.a, "fs", "good")
	r.record(t, r.a, kindOwn+"00000000000000000000000000000000", "in a removed bucket")
	require.NoError(t, r.first(t))
	d := newDownloadRig(t, r)
	m, _ := d.whole(t)
	assert.False(t, m.Complete)
	assert.Contains(t, d.downloads(t), `"complete": false, "skipped_recordings": 1}`)
	assert.NotContains(t, d.downloads(t), `"complete": true`)
}

// TestDownloadHeadAndRange: HEAD tells the size and is no download; a range gets
// the whole archive.
func TestDownloadHeadAndRange(t *testing.T) {
	r := newJobRig(t)
	require.NoError(t, r.first(t))
	d := newDownloadRig(t, r)
	res := d.request(t, http.MethodHead, r.ofA.ExportID.String())
	require.NoError(t, res.readErr)
	assert.Equal(t, http.StatusOK, res.status)
	assert.Empty(t, res.body)
	assert.Empty(t, d.downloads(t))
	size := res.length
	res = d.request(t, http.MethodGet, r.ofA.ExportID.String(), [2]string{"Range", "bytes=100-199"}, [2]string{"If-Range", "x"})
	require.NoError(t, res.readErr)
	assert.Equal(t, http.StatusOK, res.status)
	assert.Empty(t, res.header.Get("Content-Range"))
	assert.EqualValues(t, size, len(res.body))
	assert.NotEmpty(t, d.downloads(t))
}

// firstWrite calls do before the first byte of an answer.
type firstWrite struct {
	http.ResponseWriter
	do func()
}

func (f *firstWrite) Write(p []byte) (int, error) {
	if f.do != nil {
		f.do()
		f.do = nil
	}
	return f.ResponseWriter.Write(p)
}

// TestDownloadAudited: the audit event is there before the first byte, and without
// it there is no byte.
func TestDownloadAudited(t *testing.T) {
	r := newJobRig(t)
	require.NoError(t, r.first(t))
	d := newDownloadRig(t, r)
	var before []string
	d.response = func(w http.ResponseWriter) http.ResponseWriter {
		return &firstWrite{w, func() { before = append(before, d.downloads(t)) }}
	}
	d.whole(t)
	require.Len(t, before, 1)
	assert.Contains(t, before[0], r.ofA.ExportID.String())

	r.ddl(t, "ALTER TABLE audit_event ADD CONSTRAINT refused CHECK (action <> 'org_export.download') NOT VALID")
	res := d.request(t, http.MethodGet, r.ofA.ExportID.String())
	require.NoError(t, res.readErr)
	assert.Equal(t, http.StatusServiceUnavailable, res.status)
	assert.Equal(t, "the export cannot be read now\n", string(res.body))
	assert.Empty(t, res.header.Get("Content-Disposition"))
	assert.Equal(t, before[0], d.downloads(t))
}
